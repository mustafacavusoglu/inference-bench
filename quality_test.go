package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// closedLoop is an ideal server under a closed loop: each of n workers sends its next request when the previous
// one ends. Start-up is staggered over one request, and the first request of every worker is warmup, as in runLevel.
func closedLoop(n, perWorker int, e2e time.Duration, in, out int) []Result {
	t0 := time.Now()
	var res []Result
	for w := 0; w < n; w++ {
		at := t0.Add(e2e * time.Duration(w) / time.Duration(n))
		for i := 0; i <= perWorker; i++ {
			res = append(res, Result{OK: true, Warm: i == 0, Arrival: at, Start: at, First: at.Add(e2e / 10), Last: at.Add(e2e), In: in, Out: out})
			at = at.Add(e2e)
		}
	}
	return res
}

func near(got, want, tol float64) bool { return math.Abs(got-want) <= tol*want }

// One table row must agree with itself: req/s × tokens per request = tok/s, and level / E2E = req/s (Little's law).
func TestRatesAreConsistent(t *testing.T) {
	for _, n := range []int{1, 8, 64} {
		s := summarize(float64(n), closedLoop(n, 4, 2*time.Second, 512, 256), SLO{TTFTms: 2000, TPOTms: 100})
		if want := s.ReqPerS * s.OutTokensMean; !near(s.OutTokPerS, want, 0.03) {
			t.Errorf("level %d: %.1f output tok/s, but req/s × tokens = %.1f", n, s.OutTokPerS, want)
		}
		if want := s.ReqPerS * s.InTokensMean; !near(s.InTokPerS, want, 0.01) {
			t.Errorf("level %d: %.1f input tok/s, but req/s × tokens = %.1f", n, s.InTokPerS, want)
		}
		// The stage average includes the tail in which workers stop one after the other: at most half a request
		// per worker over 4 (−1/8). The old formula also dropped the warmup requests and was a further 11% lower.
		if ideal := float64(n) / 2; s.ReqPerS > ideal*1.01 || s.ReqPerS < ideal*0.87 {
			t.Errorf("level %d: %.2f req/s, Little's law gives %.2f", n, s.ReqPerS, ideal)
		}
		if s.GoodputRPS != s.ReqPerS {
			t.Errorf("level %d: every request meets the SLO, goodput %.2f must equal req/s %.2f", n, s.GoodputRPS, s.ReqPerS)
		}
	}
}

func TestItemRatesUseTheSameWindow(t *testing.T) {
	res := closedLoop(8, 4, time.Second, 100, 4) // Out = 4 items per answer
	for i := range res {
		res[i].First = res[i].Last
	}
	s := summarizeItems(8, res, SLO{E2Ems: 2000})
	if s.ItemsPerS == nil || !near(*s.ItemsPerS, 4*s.ReqPerS, 0.01) || !near(s.InTokPerS, 100*s.ReqPerS, 0.01) {
		t.Fatalf("items/s %v, input tok/s %v, req/s %v", *s.ItemsPerS, s.InTokPerS, s.ReqPerS)
	}
}

// The end-of-text token has no text but is in usage: the chunk with finish_reason ends the answer. Without it a
// 2-token answer (one word and the end token) has TPOT 0.
func TestFinishChunkEndsTheAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"Evet"},"finish_reason":null}]}`+"\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(60 * time.Millisecond)
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":""},"finish_reason":"stop"}]}`+"\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(60 * time.Millisecond) // the usage chunk and [DONE] are not tokens
		fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	r := testRunner(t, srv.URL).send(context.Background(), Req{Messages: []Message{{"user", "hi"}}, MaxTokens: 10}, false, time.Time{})
	if gap := ms(r.Last.Sub(r.First)); !r.OK || r.Out != 2 || gap < 50 || gap > 110 {
		t.Fatalf("the second token came 60 ms after the first, measured %.0f ms: %+v", gap, r)
	}
}

func TestStageWarnings(t *testing.T) {
	has := func(ws []string, part string) bool {
		for _, w := range ws {
			if strings.Contains(w, part) {
				return true
			}
		}
		return false
	}
	cfg, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://h"},"load":{"mode":"rate","levels":[8]}}`))
	if err != nil {
		t.Fatal(err)
	}
	cal := &Calibration{OverheadTokens: 30}
	res := closedLoop(4, 3, time.Second, 512, 256) // sends for 3.75 s, one request takes 1 s
	s := summarize(8, res, cfg.SLO)
	s.Server = &ServerStats{PrefixHit: ptr(6.0), prefixStage: true} // the chat template alone: 30 of 512 tokens
	if ws := stageWarnings(cfg, cal, &s, res); len(ws) != 0 {
		t.Fatal("a good stage has no warning:", ws)
	}

	s.Server.PrefixHit = ptr(89.0)
	if ws := stageWarnings(cfg, cal, &s, res); !has(ws, "prefix cache") {
		t.Error("the same prompts were sent before:", ws)
	}
	s.Server.prefixStage = false
	if ws := stageWarnings(cfg, cal, &s, res); len(ws) != 0 {
		t.Error("the gauge of old vLLM versions says nothing about this stage:", ws)
	}
	s.Server.prefixStage = true
	shared := cfg
	shared.Dataset.SharedPrefixTokens = 400
	if ws := stageWarnings(shared, cal, &s, res); len(ws) != 0 {
		t.Error("hits are expected with a shared prefix:", ws)
	}

	short := closedLoop(4, 1, time.Second, 512, 256) // sends for 1.75 s
	s = summarize(8, short, cfg.SLO)
	if ws := stageWarnings(cfg, cal, &s, short); !has(ws, "load.min_duration_s") {
		t.Error("too short for a steady rate:", ws)
	}
	overload := s
	overload.TTFT = &Dist{P95: 9999}
	if ws := stageWarnings(cfg, cal, &overload, short); len(ws) != 0 {
		t.Error("the stage already fails the SLO:", ws)
	}
	closed := cfg
	closed.Load.Mode = "concurrency"
	if ws := stageWarnings(closed, cal, &s, short); len(ws) != 0 {
		t.Error("the closed loop starts at its full load:", ws)
	}

	res[0].OK, res[0].Err = false, "HTTP 500"
	s = summarize(8, res, cfg.SLO)
	if ws := stageWarnings(cfg, cal, &s, res); s.Errors != 0 || !has(ws, "HTTP 500") {
		t.Error("a failed warmup request is in no error count, so it needs a warning:", ws)
	}
}

func TestCapacityGapWarning(t *testing.T) {
	run := func(ttft ...float64) *Run {
		r := &Run{Config: Config{SLO: SLO{TTFTms: 1000, TPOTms: 100}}}
		for i, v := range ttft {
			r.Stages = append(r.Stages, Stage{Level: float64(int(1) << i), OK: 10, TTFT: &Dist{P95: v}, TPOT: &Dist{P95: 10}})
		}
		return r
	}
	if w := capacityGapWarning(run(100, 200, 5000)); w != "" {
		t.Error("levels fail above the capacity only:", w)
	}
	if w := capacityGapWarning(run(100, 5000, 200)); !strings.Contains(w, "kapasitesi 4") || !strings.Contains(w, "olan 2") {
		t.Error("level 2 failed below the capacity:", w)
	}
}

// base.json is the reference measurement: a changed value makes new results incomparable with old ones.
func TestBaseConfig(t *testing.T) {
	b, err := os.ReadFile("base.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseConfig(b)
	if err != nil {
		t.Fatal(err)
	}
	if c.Endpoint.URL != "http://localhost:8000" || c.Endpoint.MetricsURL != c.Endpoint.URL+"/metrics" || c.Endpoint.APIKey != "" {
		t.Error("endpoint", c.Endpoint)
	}
	if d := c.Dataset; d.Type != "synthetic" || d.InputTokens != 512 || d.OutputTokens != 256 || d.InputStd != 0 || d.OutputStd != 0 || d.SharedPrefixTokens != 0 {
		t.Error("dataset", d)
	}
	if l := c.Load; l.Mode != "concurrency" || !slices.Equal(l.Levels, []float64{1, 2, 4, 8, 16, 32, 64}) || l.RequestsPerStage != 100 || l.Warmup != 4 {
		t.Error("load", l)
	}
	if !c.IgnoreEOS || c.SLO.TTFTms != 2000 || c.SLO.TPOTms != 100 {
		t.Error("ignore_eos / slo", c.IgnoreEOS, c.SLO)
	}
	if c.Seed != 0 {
		t.Error("a fixed seed repeats the prompts: the second run would hit the prefix cache and show a TTFT that is too low")
	}
}

func TestOldRates(t *testing.T) {
	run := func(v, api string) *Run {
		r := synthRun("r", "concurrency", [3]float64{1, 20, 50})
		r.Config.API, r.Config.SLO.E2Ems = api, 1000
		r.Stages[0].ItemsPerS, r.Stages[0].E2E = pf(10), &Dist{P95: 5}
		r.Resolved = &Resolved{IbenchVersion: v}
		return r
	}
	for v, want := range map[string]bool{"0.3.2": true, "0.4.0": true, "v0.4.0": true, "": true, "0.4.1": false, "0.4.2": false, "0.4.10": false, "0.10.0": false, "1.0.0": false, "dev": false} {
		if oldRates(run(v, "chat")) != want {
			t.Errorf("version %q: want %v", v, want)
		}
	}
	if oldRates(&Run{}) {
		t.Error("a run that never reached the server has no version to judge")
	}
	for _, c := range []struct {
		a, b, api string
		code      int
	}{{"0.4.0", "0.4.2", "embeddings", 2}, {"0.4.2", "0.4.0", "rerank", 2}, {"0.4.0", "0.4.0", "embeddings", 0}, {"0.4.1", "0.4.2", "embeddings", 0},
		{"0.4.0", "0.4.2", "chat", 0}} { // chat is gated by tok/s, which was right before
		if got := compareCLIErr(t, run(c.a, c.api), run(c.b, c.api)); got != c.code {
			t.Errorf("%s %s → %s: exit %d, want %d", c.api, c.a, c.b, got, c.code)
		}
	}
}
