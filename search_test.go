package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

func probeLevels(sr *SearchResult) string {
	var b strings.Builder
	for _, p := range sr.Probes {
		fmt.Fprintf(&b, "%g%s ", p.Level, map[bool]string{true: "+", false: "-"}[p.Pass])
	}
	return strings.TrimSpace(b.String())
}

func TestSearchLevels(t *testing.T) {
	capAt := func(c float64, failConfirm bool) func(float64, bool) (bool, error) {
		return func(l float64, confirm bool) (bool, error) { return l <= c && !(confirm && failConfirm), nil }
	}
	sr, _ := searchLevels(SearchCfg{Min: 1, Max: 256, MaxSteps: 8}, true, capAt(13, false))
	if got := probeLevels(sr); got != "1+ 2+ 4+ 8+ 16- 12+ 14- 13+" || *sr.FoundLevel != 13 || sr.Confirmed {
		t.Fatal(got, *sr.FoundLevel)
	}
	// max_steps stops the bisection early; the last passing level is the result
	if sr, _ = searchLevels(SearchCfg{Min: 1, Max: 256, MaxSteps: 6}, true, capAt(13, false)); *sr.FoundLevel != 12 || len(sr.Probes) != 6 {
		t.Fatal(probeLevels(sr))
	}
	// confirm passes / fails (one step down to the next lower passing level)
	if sr, _ = searchLevels(SearchCfg{Min: 1, Max: 256, MaxSteps: 8, Confirm: true}, true, capAt(13, false)); !sr.Confirmed || *sr.FoundLevel != 13 || !sr.Probes[8].Confirm {
		t.Fatal(probeLevels(sr))
	}
	if sr, _ = searchLevels(SearchCfg{Min: 1, Max: 256, MaxSteps: 8, Confirm: true}, true, capAt(13, true)); sr.Confirmed || *sr.FoundLevel != 12 {
		t.Fatal(probeLevels(sr), *sr.FoundLevel)
	}
	// max meets the SLO; min does not
	if sr, _ = searchLevels(SearchCfg{Min: 2, Max: 20, MaxSteps: 8}, true, capAt(100, false)); probeLevels(sr) != "2+ 4+ 8+ 16+ 20+" || *sr.FoundLevel != 20 {
		t.Fatal(probeLevels(sr))
	}
	if sr, _ = searchLevels(SearchCfg{Min: 4, Max: 20, MaxSteps: 8, Confirm: true}, true, capAt(1, false)); sr.FoundLevel != nil || len(sr.Probes) != 1 {
		t.Fatal(probeLevels(sr))
	}
	// rate mode: 2 significant digits, stops when the gap is ≤ 10%
	sr, _ = searchLevels(SearchCfg{Min: 0.5, Max: 100, MaxSteps: 12}, false, capAt(3.7, false))
	if got := probeLevels(sr); got != "0.5+ 1+ 2+ 4- 3+ 3.5+ 3.8-" || *sr.FoundLevel != 3.5 {
		t.Fatal(got)
	}
	for _, p := range sr.Probes {
		if s := strconv.FormatFloat(p.Level, 'g', -1, 64); len(strings.Trim(strings.Replace(s, ".", "", 1), "0")) > 2 {
			t.Fatal("more than 2 significant digits:", s)
		}
	}
}

func TestSearchConfig(t *testing.T) {
	ep := `"endpoint":{"type":"url","url":"http://x"}`
	if _, err := parseConfig([]byte(`{` + ep + `,"load":{"levels":[1,2],"search":{"max":8}}}`)); err == nil || !strings.Contains(err.Error(), "birlikte kullanılamaz") {
		t.Fatal("levels + search must be rejected:", err)
	}
	c, err := parseConfig([]byte(`{` + ep + `,"load":{"search":{}}}`))
	if err != nil || c.Load.Levels != nil || *c.Load.Search != (SearchCfg{Min: 1, Max: 256, MaxSteps: 8}) {
		t.Fatal(err, c.Load)
	}
	if c, _ = parseConfig([]byte(`{` + ep + `}`)); len(c.Load.Levels) != 7 {
		t.Fatal("default levels", c.Load.Levels)
	}
	b, _ := os.ReadFile("search.example.json")
	if c, err = parseConfig(b); err != nil || c.Load.Search == nil || !c.Load.Search.Confirm || c.Load.MinDurationS != 60 {
		t.Fatal("search.example.json", err, c.Load)
	}
	for _, bad := range []string{`"search":{"min":8,"max":4}`, `"search":{"max":5000}`, `"search":{"max_steps":51}`, `"min_duration_s":-1`} {
		if _, err := parseConfig([]byte(`{` + ep + `,"load":{` + bad + `}}`)); err == nil {
			t.Error(bad, "must be rejected")
		}
	}
	// multi-target: a target's search replaces the shared levels (and the other way round)
	mc, _, err := parseMulti([]byte(`{` + ep + `,"load":{"levels":[1,2]},"targets":[{` + ep + `,"load":{"search":{"max":16}}},{"name":"b",` + ep + `}]}`))
	if err != nil || mc.Targets[0].Load.Search == nil || mc.Targets[0].Load.Levels != nil || len(mc.Targets[1].Load.Levels) != 2 {
		t.Fatal(err, mc.Targets)
	}
}

// Against the mock: TPOT ≈ 4 ms × (1 + running/8), so a 9 ms TPOT SLO holds up to c≈9 and breaks clearly by c=16.
func TestSearchEndToEndMock(t *testing.T) {
	srv := httptest.NewServer(newMock("mock-model", 1).handler())
	defer srv.Close()
	r := runAgainst(t, srv.URL, `{"endpoint":{"type":"url","url":"%s"},"dataset":{"input_tokens":40,"output_tokens":10},
		"load":{"search":{"min":1,"max":32,"max_steps":6,"confirm":true},"requests_per_stage":8,"warmup":0},
		"slo":{"ttft_ms":1000,"tpot_ms":9},"prometheus":{"enabled":false},"local_gpu":false}`)
	sr := r.Search
	if sr == nil || sr.FoundLevel == nil || *sr.FoundLevel < 4 || *sr.FoundLevel >= 16 || len(sr.Probes) != len(r.Stages) {
		t.Fatalf("search %+v stages %d", sr, len(r.Stages))
	}
	for i, p := range sr.Probes {
		if r.Stages[i].Level != p.Level || meetsSLO(&r.Stages[i], r.Config.SLO) != p.Pass {
			t.Fatal("probe and stage differ", i, p, r.Stages[i].Level)
		}
	}
	if rec := recommend(r); rec == nil || rec.Level != *sr.FoundLevel {
		t.Fatal("recommend must agree with the search", rec, *sr.FoundLevel)
	}
	var out strings.Builder
	printStages(&out, r)
	if !strings.Contains(out.String(), "otomatik arama: SLO içindeki en yüksek seviye") {
		t.Fatal(out.String())
	}
	t.Log(probeLevels(sr), "confirmed:", sr.Confirmed)
}

func TestMinDuration(t *testing.T) {
	srv := httptest.NewServer(newMock("mock-model", 1).handler())
	defer srv.Close()
	r := runAgainst(t, srv.URL, `{"endpoint":{"type":"url","url":"%s"},"dataset":{"input_tokens":40,"output_tokens":4},
		"load":{"levels":[2],"requests_per_stage":2,"warmup":0,"min_duration_s":1},"prometheus":{"enabled":false},"local_gpu":false}`)
	if s := r.Stages[0]; s.TEnd-s.TStart < 0.95 || s.Requests <= 8 || s.Errors > 0 {
		t.Fatalf("stage not extended: %.2f s, %d requests, %d errors", s.TEnd-s.TStart, s.Requests, s.Errors)
	}
}

// Stages out of level order (load.search) must render; recommend picks the highest level, a level that failed
// once (confirm) does not count.
func TestRecommendAndReportOutOfOrder(t *testing.T) {
	st := func(level, ttft float64) Stage {
		return Stage{Level: level, Requests: 10, OK: 10, TTFT: &Dist{P95: ttft}}
	}
	r := &Run{Config: Config{SLO: SLO{TTFTms: 100, TPOTms: 100}, Load: LoadCfg{Mode: "concurrency"}},
		Stages: []Stage{st(1, 10), st(2, 20), st(4, 200), st(3, 50), st(3, 150)},
		Search: &SearchResult{FoundLevel: ptr(2.0), Probes: []SearchProbe{{1, true, false}, {2, true, false}, {4, false, false}, {3, true, false}, {3, false, true}}}}
	if rec := recommend(r); rec == nil || rec.Level != 2 {
		t.Fatal("recommend", rec)
	}
	r.Stages = r.Stages[:4]
	if rec := recommend(r); rec == nil || rec.Level != 3 {
		t.Fatal("recommend must take the highest passing level, not the last one", rec)
	}
	b, _ := json.Marshal(r)
	html := string(renderReport([][]byte{b}))
	if !strings.Contains(html, `"search":{"found_level":2`) || !strings.Contains(html, "Otomatik arama: SLO içindeki en yüksek seviye") ||
		!strings.Contains(html, "sort((a, b) => a.level - b.level)") {
		t.Fatal("report misses the search result or the level sort")
	}
}
