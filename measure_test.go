package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// streamServer streams `chunks` content chunks (first after ttft, then every itl), reports usageTok
// completion tokens, and ends with [DONE] only when done is true.
func streamServer(ttft, itl time.Duration, chunks, usageTok int, done bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
			return
		}
		f := w.(http.Flusher)
		time.Sleep(ttft)
		for i := 0; i < chunks; i++ {
			if i > 0 {
				time.Sleep(itl)
			}
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"tok "},"finish_reason":null}]}`+"\n\n")
			f.Flush()
		}
		if done {
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":%d}}\n\ndata: [DONE]\n\n", usageTok)
		}
	}))
}

func testRunner(t *testing.T, root string) *Runner {
	cfg, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://x"}}`))
	if err != nil {
		t.Fatal(err)
	}
	rn := NewRunner("t", cfg, t.TempDir(), func(*Run) {})
	rn.root, rn.model, rn.client = root, "m", http.DefaultClient
	return rn
}

func TestTruncatedStreamIsError(t *testing.T) {
	cut := streamServer(0, 0, 3, 0, false)
	defer cut.Close()
	r := testRunner(t, cut.URL).send(context.Background(), Req{Messages: []Message{{"user", "hi"}}, MaxTokens: 3}, false, time.Time{})
	if r.OK || !strings.Contains(r.Err, "yarıda kesildi") {
		t.Fatalf("truncated stream must fail: %+v", r)
	}
	short := streamServer(0, 0, 3, 3, true) // honest end, but 3 of 10 tokens although ignore_eos was asked
	defer short.Close()
	rn := testRunner(t, short.URL)
	if r := rn.send(context.Background(), Req{Messages: []Message{{"user", "hi"}}, MaxTokens: 10}, true, time.Time{}); r.OK || !strings.Contains(r.Err, "ignore_eos") {
		t.Fatalf("early stop with ignore_eos must fail: %+v", r)
	}
	if r := rn.send(context.Background(), Req{Messages: []Message{{"user", "hi"}}, MaxTokens: 10}, false, time.Time{}); !r.OK || r.Out != 3 {
		t.Fatalf("without ignore_eos a short answer is fine: %+v", r)
	}
}

// Two runs send different prompts, config.seed = resolved.seed sends the same ones again, and the
// shared prefix stays the first message of every request.
func TestSeedAndUniquePrompts(t *testing.T) {
	mock := newMock("mock-model", 1).handler()
	var mu sync.Mutex
	var users []string
	var systems map[string]int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			var body struct{ Messages []Message }
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			json.Unmarshal(b, &body)
			mu.Lock()
			for _, m := range body.Messages {
				if m.Role == "system" {
					systems[m.Content.(string)]++
				} else {
					users = append(users, m.Content.(string))
				}
			}
			mu.Unlock()
		}
		mock.ServeHTTP(w, r)
	}))
	defer srv.Close()
	cfg := `{"endpoint":{"type":"url","url":"%s"},%s"dataset":{"input_tokens":60,"output_tokens":4,"shared_prefix_tokens":30},
		"load":{"levels":[1],"requests_per_stage":3,"warmup":0},"prometheus":{"enabled":false},"local_gpu":false}`
	collect := func(seed string) ([]string, int64) {
		users, systems = nil, map[string]int{}
		r := runAgainst(t, srv.URL, fmt.Sprintf(cfg, "%s", seed))
		for _, n := range systems {
			if len(systems) != 1 || n != 5 { // one shared prefix in all 5 level requests (1 warmup + max(3, 4×1))
				t.Fatal("shared prefix not shared", systems)
			}
		}
		return users, r.Resolved.Seed
	}
	a, seedA := collect("")
	b, _ := collect("")
	again, _ := collect(fmt.Sprintf(`"seed":%d,`, seedA))
	if strings.Join(a, "|") == strings.Join(b, "|") {
		t.Fatal("two runs sent the same prompts")
	}
	if strings.Join(a, "|") != strings.Join(again, "|") {
		t.Fatal("the same seed must send the same prompts")
	}
	seen := map[string]bool{}
	for _, u := range append(a, b...) {
		first := strings.SplitN(u, "\n", 2)[0]
		if seen[first] {
			t.Fatal("two requests start the same way:", first)
		}
		seen[first] = true
	}
}

func TestShareGPTNoRepeats(t *testing.T) {
	cfg, _ := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://x"},"dataset":{"type":"sharegpt"}}`))
	rn := NewRunner("t", cfg, t.TempDir(), func(*Run) {})
	rn.rnd, rn.nrnd, rn.vocab, rn.pcal = rand.New(rand.NewSource(1)), rand.New(rand.NewSource(2)), vocabulary(), &Calibration{TokensPerWord: 1.3}
	rows := sharegptRows()
	distinct := map[string]bool{}
	for _, r := range rows {
		distinct[r.Prompt] = true
	}
	for round := 0; round < 2; round++ { // the second pass is a new shuffle, again without repeats
		pool, err := rn.buildPool(len(rows))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, q := range pool {
			got[strings.SplitN(q.Messages[0].Content.(string), "\n", 2)[1]] = true
		}
		if len(got) != len(distinct) {
			t.Fatalf("pass %d: %d distinct prompts of %d", round, len(got), len(distinct))
		}
	}
}

// Rate mode with max_concurrency 1: requests wait for the slot, and that wait is part of TTFT.
func TestRateModeTTFTIncludesClientQueue(t *testing.T) {
	srv := streamServer(50*time.Millisecond, 10*time.Millisecond, 5, 5, true)
	defer srv.Close()
	r := runAgainst(t, srv.URL, `{"endpoint":{"type":"url","url":"%s"},"ignore_eos":false,"dataset":{"output_tokens":5},
		"load":{"mode":"rate","levels":[50],"requests_per_stage":8,"max_concurrency":1,"warmup":0},
		"prometheus":{"enabled":false},"local_gpu":false}`)
	s := r.Stages[0]
	if s.ClientQueue == nil || s.ClientQueue.Max < 200 {
		t.Fatal("expected client queueing", s.ClientQueue)
	}
	if s.TTFT.Max < s.ClientQueue.Max+45 || s.E2E.Max < s.ClientQueue.Max+85 {
		t.Fatalf("TTFT/E2E must count from arrival: ttft %+v e2e %+v queue %+v", *s.TTFT, *s.E2E, *s.ClientQueue)
	}
}

func TestServerDeltaAndInTokens(t *testing.T) {
	a := map[string][]float64{"vllm:e2e_request_latency_seconds_count": {1}}
	b := map[string][]float64{"vllm:e2e_request_latency_seconds_count": {3}}
	if s := serverDelta(a, b); s.Preemptions != nil {
		t.Fatal("missing preemption metric must be null, got", *s.Preemptions)
	}
	a["vllm:num_preemptions_total"], b["vllm:num_preemptions_total"] = []float64{2}, []float64{2}
	if s := serverDelta(a, b); s.Preemptions == nil || *s.Preemptions != 0 {
		t.Fatal("preemptions", s.Preemptions)
	}
	t0 := time.Now()
	res := []Result{
		{OK: true, Start: t0, Arrival: t0, First: t0.Add(time.Millisecond), Last: t0.Add(2 * time.Millisecond), In: 100, Out: 2},
		{OK: true, Start: t0, Arrival: t0, First: t0.Add(time.Millisecond), Last: t0.Add(2 * time.Millisecond), In: -1, Out: 2},
	}
	if s := summarize(1, res, SLO{TTFTms: 1000, TPOTms: 1000}); s.InTokensMean != 100 {
		t.Fatal("in_tokens_mean must divide by requests with usage", s.InTokensMean)
	}
}
