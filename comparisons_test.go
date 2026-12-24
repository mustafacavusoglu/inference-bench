package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const cmpTargets = `"targets":[{"name":"a","endpoint":{"type":"url","url":"http://a"}},{"name":"b","endpoint":{"type":"url","url":"http://b"}},
	{"name":"giriş","endpoint":{"type":"url","url":"http://c"}}]`

func TestParseComparisons(t *testing.T) {
	mc, _, err := parseMulti([]byte(`{` + cmpTargets + `,"comparisons":[{"name":"x","targets":["a","b"]},
		{"name":"y","targets":["a","giriş"],"files":["old.json"],"metrics":["ttft.p95"],"sections":["summary","table"],"baseline":"old.json"}]}`))
	if err != nil || len(mc.Comparisons) != 2 {
		t.Fatal(err, mc.Comparisons)
	}
	if c := mc.Comparisons[1]; c.MaxDrop == nil || *c.MaxDrop != 10 || c.Baseline != "old.json" || c.Files[0] != "old.json" {
		t.Errorf("default max_drop / fields: %+v", c)
	}
	// the generated names of an input sweep are members too
	if _, _, err := parseMulti([]byte(`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"input_tokens_sweep":[1024,2048]},
		"comparisons":[{"name":"s","targets":["giriş 1024","giriş 2048"]}]}`)); err != nil {
		t.Error("input sweep names:", err)
	}
	many := `"x","y","z","w","v","u","t"` // 2 targets + 7 files = 9 members
	for bad, want := range map[string]string{
		`[{"name":"x","targets":["a","nope"]}]`:                               "bilinmeyen hedef",
		`[{"name":"x","targets":["a"]}]`:                                      "en az 2",
		`[{"name":"x","targets":["a","b"],"files":[` + many + `]}]`:           "en fazla 8",
		`[{"name":"x","targets":["a","a"]}]`:                                  "iki kez",
		`[{"name":"x","targets":["a","b"],"metrics":["nope"]}]`:               "bilinmeyen metrik",
		`[{"name":"x","targets":["a","b"],"sections":["nope"]}]`:              "bilinmeyen bölüm",
		`[{"name":"x","targets":["a","b"],"baseline":"c"}]`:                   "üyesi değil",
		`[{"name":"x","targets":["a","b"],"max_drop":5}]`:                     "yalnız baseline",
		`[{"name":"x","targets":["a","b"],"baseline":"a","max_drop":-1}]`:     "0 veya pozitif",
		`[{"name":"x","targets":["a","b"],"title":"t"}]`:                      "unknown field",
		`[{"name":"x","targets":["a","b"]},{"name":"x","targets":["a","b"]}]`: "tekrar ediyor",
		`[{"targets":["a","b"]}]`:                                             "name gerekli",
		`[{"name":"x","targets":["a","b"],"plan":{"target_users":-1}}]`:       "plan",
		`[]`:           "1–16",
		`{"name":"x"}`: "1–16",
		`[{"name":"` + strings.Repeat("ş", 101) + `","targets":["a","b"]}]`: "100 karakter",
	} {
		_, ok, err := parseMulti([]byte(`{` + cmpTargets + `,"comparisons":` + bad + `}`))
		if !ok || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v (want %q)", bad, err, want)
		}
	}
	if _, ok, err := parseMulti([]byte(`{"endpoint":{"type":"url","url":"http://a"},"comparisons":[]}`)); !ok || err == nil {
		t.Error("comparisons without targets must be refused")
	}
	if err := validateComparisons([]Comparison{{Name: "x", Targets: []string{"a", "b"}, Baseline: "a", MaxDrop: ptr(math.NaN())}}, []string{"a", "b"}); err == nil {
		t.Error("NaN max_drop accepted")
	}
	taken := map[string]bool{}
	if a, b := fileSlug("Llama ↔ Qwen", "k", taken), fileSlug("llama qwen", "k", taken); a != "Llama-Qwen" || b != "llama-qwen-2" {
		t.Errorf("slugs %q %q", a, b)
	}
}

// writeBaseline writes a synthetic run that is far better than the mock: level 1 and 2 in SLO at 1e6 tok/s.
func writeBaseline(t *testing.T, path string) {
	cfg, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://old"},"slo":{"ttft_ms":1000,"tpot_ms":50}}`))
	if err != nil {
		t.Fatal(err)
	}
	r := &Run{Name: "llama-kasim", Status: "done", Config: cfg}
	for _, l := range []float64{1, 2} {
		r.Stages = append(r.Stages, Stage{Level: l, Requests: 6, OK: 6, OutTokPerS: 1e6, TTFT: &Dist{P95: 1}, TPOT: &Dist{P95: 0.1}})
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, r.JSON(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestComparisonFiles(t *testing.T) {
	dir := t.TempDir()
	writeBaseline(t, filepath.Join(dir, "old", "run.json"))
	os.WriteFile(filepath.Join(dir, "notrun.json"), []byte(`{"name":"x"}`), 0o644)
	mc, _, err := parseMulti([]byte(`{` + cmpTargets + `,"comparisons":[{"name":"x","targets":["a"],"files":["old/run.json"],"baseline":"old/run.json"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := loadComparisonFiles(mc.Comparisons, dir, mc.Targets); err != nil || len(mc.Comparisons[0].fileRuns) != 1 {
		t.Fatal("relative path:", err)
	}
	for f, want := range map[string]string{"missing.json": "missing.json", "notrun.json": "run dosyası değil"} {
		mc.Comparisons[0].Files, mc.Comparisons[0].Baseline = []string{f}, ""
		if err := loadComparisonFiles(mc.Comparisons, dir, mc.Targets); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", f, err)
		}
	}
	// items/s of a version before 0.4.1 is too low: such a baseline would hide a drop of a new embeddings target
	mc.Comparisons[0].Files, mc.Comparisons[0].Baseline = []string{"emb.json"}, "emb.json"
	for v, ok := range map[string]bool{"0.4.0": false, "0.4.1": true} {
		cfg := mc.Targets[0]
		cfg.API = "embeddings"
		r := &Run{Name: "x", Status: "done", Config: cfg, Resolved: &Resolved{IbenchVersion: v}, Stages: []Stage{}}
		os.WriteFile(filepath.Join(dir, "emb.json"), r.JSON(), 0o644)
		if err := loadComparisonFiles(mc.Comparisons, dir, []Config{cfg}); (err == nil) != ok {
			t.Errorf("baseline of %s: %v", v, err)
		}
	}
	// a baseline in rate mode cannot gate a concurrency target
	mc.Targets[0].Load.Mode = "rate"
	mc.Comparisons[0].Files, mc.Comparisons[0].Baseline = []string{"old/run.json"}, "old/run.json"
	if err := loadComparisonFiles(mc.Comparisons, dir, mc.Targets); err == nil || !strings.Contains(err.Error(), "karşılaştırılamaz") {
		t.Errorf("mode mismatch: %v", err)
	}
}

func cmpConfig(t *testing.T, urlB, comparisons string) string {
	o := newOverlapMocks(t)
	if urlB == "" {
		urlB = o.urls[1]
	}
	dir := filepath.Join(t.TempDir(), "cfg")
	writeBaseline(t, filepath.Join(dir, "old", "llama.json"))
	cfg := filepath.Join(dir, "multi.json")
	os.WriteFile(cfg, []byte(fmt.Sprintf(`{%s, "targets": [{"name":"Llama 8B","endpoint":{"type":"url","url":"%s"}},
		{"name":"Qwen 7B","endpoint":{"type":"url","url":"%s"}}], "comparisons": %s}`, multiShared, o.urls[0], urlB, comparisons)), 0o644)
	return cfg
}

func TestMultiComparisonsGate(t *testing.T) {
	cfg := cmpConfig(t, "", `[{"name":"Llama ↔ Qwen","targets":["Llama 8B","Qwen 7B"]},
		{"name":"llama qwen","targets":["Qwen 7B","Llama 8B"],"metrics":["ttft.p95"],"sections":["summary","table"]},
		{"name":"Llama: geçen ay ↔ bugün","targets":["Llama 8B"],"files":["old/llama.json"],"baseline":"old/llama.json","max_drop":10}]`)
	out := filepath.Join(t.TempDir(), "out")
	if c := runCLI(cfg, out, ""); c != exitGate {
		t.Fatalf("exit %d, 3 expected (baseline file is much better)", c)
	}
	for _, f := range []string{"compare-Llama-Qwen.html", "compare-llama-qwen-2.html", "compare-Llama-gecen-ay-bugun.html", "comparison.html"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Error(err)
		}
	}
	if h, _ := os.ReadFile(filepath.Join(out, "compare-Llama-gecen-ay-bugun.html")); !strings.Contains(string(h), "llama") {
		t.Error("file member missing from the report")
	}
	var sum GroupSummary
	readJSON(t, filepath.Join(out, "summary.json"), &sum)
	if len(sum.Comparisons) != 3 {
		t.Fatalf("summary comparisons: %+v", sum.Comparisons)
	}
	g := sum.Comparisons[2]
	if g.File != "compare-Llama-gecen-ay-bugun.html" || fmt.Sprint(g.Members) != "[Llama 8B old/llama.json]" || g.Gate == nil ||
		g.Gate.Baseline != "old/llama.json" || g.Gate.MaxDrop != 10 || fmt.Sprint(g.Gate.Failed) != "[Llama 8B]" {
		t.Errorf("gate comparison: %+v %+v", g, g.Gate)
	}
	if sum.Comparisons[0].Gate != nil || len(sum.Comparisons[0].Members) != 2 {
		t.Errorf("plain comparison: %+v", sum.Comparisons[0])
	}
	var a Run
	readJSON(t, filepath.Join(out, "Llama-8B.json"), &a)
	if a.Group == nil || len(a.Group.Comparisons) != 3 {
		t.Errorf("run group comparisons: %+v", a.Group)
	}
}

func TestMultiComparisonsSkipped(t *testing.T) {
	cfg := cmpConfig(t, "http://127.0.0.1:1", `[{"name":"iki","targets":["Llama 8B","Qwen 7B"]},
		{"name":"dosyalı","targets":["Llama 8B","Qwen 7B"],"files":["old/llama.json"],"baseline":"Qwen 7B"}]`)
	out := filepath.Join(t.TempDir(), "out")
	if c := runCLI(cfg, out, ""); c != 1 {
		t.Fatalf("exit %d, 1 expected (a target failed)", c)
	}
	var sum GroupSummary
	readJSON(t, filepath.Join(out, "summary.json"), &sum)
	if len(sum.Comparisons) != 2 {
		t.Fatalf("%+v", sum.Comparisons)
	}
	if c := sum.Comparisons[0]; c.File != "" || c.Note == "" || fmt.Sprint(c.Skipped) != "[Qwen 7B]" {
		t.Errorf("skipped comparison: %+v", c)
	}
	if _, err := os.Stat(filepath.Join(out, "compare-iki.html")); err == nil {
		t.Error("a comparison with one member was written")
	}
	c := sum.Comparisons[1]
	if c.File != "compare-dosyali.html" || len(c.Members) != 2 || fmt.Sprint(c.Skipped) != "[Qwen 7B]" || c.Gate == nil || c.Gate.Note == "" {
		t.Errorf("comparison with a failed member: %+v %+v", c, c.Gate)
	}
}

func TestServeGroupComparisons(t *testing.T) {
	o := newOverlapMocks(t)
	s, _ := newServer(t.TempDir())
	body := func(cmp string) string {
		return fmt.Sprintf(`{%s, "targets": [{"name":"a","endpoint":{"type":"url","url":"%s"}},{"name":"b","endpoint":{"type":"url","url":"%s"}}],
			"comparisons": %s}`, multiShared, o.urls[0], o.urls[1], cmp)
	}
	for _, bad := range []string{`[{"name":"x","targets":["a"],"files":["/etc/passwd"]}]`,
		`[{"name":"x","targets":["a"],"files":["old.json"],"baseline":"old.json"}]`, `[{"name":"x","targets":["a","zz"]}]`} {
		if w := do(s, "POST", "/api/runs", body(bad), nil); w.Code != 400 {
			t.Errorf("%s: %d %s", bad, w.Code, w.Body)
		}
	}
	w := do(s, "POST", "/api/runs", body(`[{"name":"<b>a ↔ b</b>","targets":["a","b"],"metrics":["ttft.p95"]}]`), nil)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var res struct{ ID, Group string }
	json.Unmarshal(w.Body.Bytes(), &res)
	for i := 0; i < 200; i++ {
		if _, busy := s.active(res.ID); !busy {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	var list []listItem
	json.Unmarshal(do(s, "GET", "/api/runs", "", nil).Body.Bytes(), &list)
	for _, it := range list {
		if it.Group == nil || len(it.Group.Comparisons) != 1 || it.Group.Comparisons[0].Name != "<b>a ↔ b</b>" {
			t.Errorf("group of %s: %+v", it.ID, it.Group)
		}
	}
	// the title is in the report, but only JSON-escaped (no raw markup)
	if w := do(s, "GET", "/api/groups/"+res.Group+"/compare/0", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "a ↔ b") ||
		strings.Contains(w.Body.String(), "<b>a ↔") {
		t.Errorf("comparison report: %d", w.Code)
	}
	for _, p := range []string{"/api/groups/" + res.Group + "/compare/1", "/api/groups/nope/compare/0", "/api/groups/" + res.Group + "/compare/x"} {
		if w := do(s, "GET", p, "", nil); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	// the history links escape the name and encode the group id
	if h := string(mustRead("web/index.html")); !strings.Contains(h, "Karşılaştır: ${esc(c.name)}") || !strings.Contains(h, "/api/groups/${encodeURIComponent(g.id)}/compare/${i}") {
		t.Error("index.html: comparison link not escaped")
	}
}

// The baseline of a comparison is the reference of the report's "Fark" table: its index goes into the view.
func TestReportViewBaseline(t *testing.T) {
	sp := reportSpec{Title: "x", Runs: []specRun{{File: "a"}, {File: "b"}}, Baseline: "b"}
	_, view, err := buildReportView(sp, "x", func(string) ([]byte, error) { return []byte("{}"), nil })
	if err != nil || !strings.Contains(string(view), `"baseline":1`) {
		t.Fatal(err, string(view))
	}
	sp.Baseline = ""
	if _, view, _ = buildReportView(sp, "x", func(string) ([]byte, error) { return []byte("{}"), nil }); strings.Contains(string(view), "baseline") {
		t.Fatal(string(view))
	}
}
