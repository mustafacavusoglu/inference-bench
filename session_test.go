package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type seenReq struct {
	at       time.Time
	msgs     []Message
	maxToken int
}

// recordingMock is the mock with every chat request body recorded.
func recordingMock(t *testing.T) (string, func() []seenReq) {
	var mu sync.Mutex
	var seen []seenReq
	h := newMock("mock-model", 1).handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			b, _ := io.ReadAll(r.Body)
			var body struct {
				Messages  []Message `json:"messages"`
				MaxTokens int       `json:"max_tokens"`
			}
			json.Unmarshal(b, &body)
			mu.Lock()
			seen = append(seen, seenReq{time.Now(), body.Messages, body.MaxTokens})
			mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []seenReq { mu.Lock(); defer mu.Unlock(); return append([]seenReq(nil), seen...) }
}

func TestMultiturnSessions(t *testing.T) {
	url, seen := recordingMock(t)
	r := runAgainst(t, url, `{"endpoint":{"type":"url","url":"%s"},
		"dataset":{"type":"multiturn","turns":3,"think_time_ms":150,"input_tokens":60,"output_tokens":4},
		"load":{"levels":[2],"requests_per_stage":12,"warmup":0},"prometheus":{"enabled":false},"local_gpu":false}`)

	// sessions: requests grouped by their first user message (turn 1 has the nonce, later turns repeat it)
	sessions := map[string][]seenReq{}
	for _, q := range seen() {
		if len(q.msgs) > 0 {
			k := q.msgs[0].Content.(string)
			sessions[k] = append(sessions[k], q)
		}
	}
	full := 0
	for _, s := range sessions {
		if len(s) == 1 && len(s[0].msgs) == 1 {
			continue // calibration
		}
		if len(s) != 3 {
			t.Fatalf("session with %d turns", len(s))
		}
		full++
		for k := 1; k < 3; k++ {
			prev, cur := s[k-1], s[k]
			n := len(prev.msgs)
			if len(cur.msgs) != n+2 || !reflect.DeepEqual(cur.msgs[:n], prev.msgs) {
				t.Fatalf("turn %d: history not sent unchanged (%d messages after %d)", k+1, len(cur.msgs), n)
			}
			if a := cur.msgs[n]; a.Role != "assistant" || a.Content != strings.Repeat("tok ", prev.maxToken) {
				t.Fatalf("turn %d: assistant message is not the received reply: %+v", k+1, a)
			}
			if u := cur.msgs[n+1]; u.Role != "user" {
				t.Fatalf("turn %d: last message %+v", k+1, u)
			}
			if gap := cur.at.Sub(prev.at); gap < 150*time.Millisecond {
				t.Fatalf("think time not respected: %v between turns", gap)
			}
		}
	}
	s := r.Stages[0]
	if full*3 != s.Requests+s.WarmupReqs || s.WarmupReqs != 2 || full < 4 {
		t.Fatalf("sessions %d, stage requests %d + warmup %d", full, s.Requests, s.WarmupReqs)
	}
	if len(s.ByTurn) != 3 {
		t.Fatalf("by_turn: %+v", s.ByTurn)
	}
	sum := 0
	for i, bt := range s.ByTurn {
		sum += bt.Requests
		if bt.Turn != i+1 || bt.TTFT == nil || (i > 0 && bt.InTokensMean <= s.ByTurn[i-1].InTokensMean) {
			t.Fatalf("turn stats: %+v", s.ByTurn)
		}
	}
	if sum != s.Requests {
		t.Fatalf("turn requests %d, stage requests %d", sum, s.Requests)
	}
	if s.Server == nil || s.Server.PrefixHit == nil || *s.Server.PrefixHit <= 0 {
		t.Fatalf("prefix cache hits expected from later turns: %+v", s.Server)
	}

	// rate mode: sessions arrive at the rate, every turn is a request
	r = runAgainst(t, url, `{"endpoint":{"type":"url","url":"%s"},"dataset":{"type":"multiturn","turns":2,"input_tokens":40,"output_tokens":4},
		"load":{"mode":"rate","levels":[20],"requests_per_stage":6,"warmup":0},"prometheus":{"enabled":false},"local_gpu":false}`)
	if s := r.Stages[0]; s.Requests != 6 || s.OK != 6 || len(s.ByTurn) != 2 || s.ByTurn[1].Requests != 3 {
		t.Fatalf("rate mode: %d/%d %+v", s.OK, s.Requests, s.ByTurn)
	}
}

func TestSessionConfig(t *testing.T) {
	c, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"type":"multiturn"}}`))
	if err != nil || c.Dataset.Turns != 4 {
		t.Fatal(err, c.Dataset.Turns)
	}
	b, _ := os.ReadFile("multiturn.example.json")
	if c, err := parseConfig(b); err != nil || c.Dataset.Type != "multiturn" || c.Dataset.ThinkTimeMs != 2000 {
		t.Fatal("multiturn.example.json", err)
	}
	for _, bad := range []string{
		`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"type":"multiturn","turns":51}}`,
		`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"type":"multiturn","think_time_ms":-1}}`,
		`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"input_tokens_sweep":[1,2]}}`, // only parseMulti expands it
	} {
		if _, err := parseConfig([]byte(bad)); err == nil {
			t.Errorf("must be rejected: %s", bad)
		}
	}
}

func TestInputSweep(t *testing.T) {
	mc, ok, err := parseMulti([]byte(`{"name":"t","endpoint":{"type":"url","url":"http://a"},"dataset":{"input_tokens_sweep":[8192,2048],"output_tokens":8}}`))
	if !ok || err != nil || mc.Sweep != "input_tokens" || len(mc.Targets) != 2 {
		t.Fatal(ok, err, mc)
	}
	if a := mc.Targets[0]; a.Name != "giriş 2048" || a.Dataset.InputTokens != 2048 || a.Dataset.OutputTokens != 8 || a.Endpoint.URL != "http://a" || a.Dataset.InputTokensSweep != nil {
		t.Errorf("target: %+v", a)
	}
	for _, bad := range []string{
		`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"input_tokens_sweep":[1,1]}}`,
		`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"input_tokens_sweep":[]}}`,
		`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"input_tokens_sweep":[1.5]}}`,
		`{"endpoint":{"type":"url","url":"http://a"},"dataset":{"type":"sharegpt","input_tokens_sweep":[1,2]}}`,
		`{"dataset":{"input_tokens_sweep":[1,2]},"targets":[{"endpoint":{"type":"url","url":"http://a"}}]}`,
		`{"targets":[{"endpoint":{"type":"url","url":"http://a"},"dataset":{"input_tokens_sweep":[1,2]}}]}`,
	} {
		if _, _, err := parseMulti([]byte(bad)); err == nil {
			t.Errorf("must be rejected: %s", bad)
		}
	}

	// end to end: the mock's max_model_len is 8192, so 9000 is skipped and the run still succeeds
	url, _ := recordingMock(t)
	cfg := filepath.Join(t.TempDir(), "sweep.json")
	os.WriteFile(cfg, []byte(`{"name":"tarama","endpoint":{"type":"url","url":"`+url+`"},
		"dataset":{"input_tokens_sweep":[200,40,9000],"output_tokens":8},"load":{"levels":[1,2],"requests_per_stage":4,"warmup":0},
		"slo":{"ttft_ms":1000,"tpot_ms":50},"prometheus":{"enabled":false},"local_gpu":false}`), 0o644)
	out := filepath.Join(t.TempDir(), "out")
	if c := runCLI(cfg, out, ""); c != 0 {
		t.Fatalf("exit %d", c)
	}
	var sum GroupSummary
	readJSON(t, filepath.Join(out, "summary.json"), &sum)
	if sum.Sweep != "input_tokens" || len(sum.Targets) != 3 {
		t.Fatalf("summary: %+v", sum)
	}
	for i, want := range []struct {
		in     int
		status string
	}{{40, "done"}, {200, "done"}, {9000, "skipped"}} {
		if tr := sum.Targets[i]; tr.InputTokens != want.in || tr.Status != want.status {
			t.Errorf("target %d: %+v", i, tr)
		}
	}
	var skipped, small Run
	readJSON(t, filepath.Join(out, sum.Targets[2].RunFile), &skipped)
	readJSON(t, filepath.Join(out, sum.Targets[0].RunFile), &small)
	if len(skipped.Stages) != 0 || len(skipped.Warnings) == 0 || !strings.Contains(skipped.Warnings[0], "atlandı") {
		t.Errorf("skipped run: %d stages, %v", len(skipped.Stages), skipped.Warnings)
	}
	if small.Group == nil || small.Group.Sweep != "input_tokens" || len(small.Stages) != 2 || small.Config.Dataset.InputTokens != 40 {
		t.Errorf("run: %+v %d", small.Group, len(small.Stages))
	}
	if h, err := os.ReadFile(filepath.Join(out, "comparison.html")); err != nil || !strings.Contains(string(h), `"sweep":"input_tokens"`) {
		t.Errorf("comparison.html: %v", err)
	}
}
