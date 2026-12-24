package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// overlapMocks are two mock servers that record whether a chat request started on one while the other had one open.
type overlapMocks struct {
	active  [2]atomic.Int32
	overlap atomic.Bool
	urls    [2]string
}

func newOverlapMocks(t *testing.T) *overlapMocks {
	o := &overlapMocks{}
	for i := range 2 {
		h := newMock("mock-model", 1).handler()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				o.active[i].Add(1)
				defer o.active[i].Add(-1)
				if o.active[1-i].Load() > 0 {
					o.overlap.Store(true)
				}
			}
			h.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		o.urls[i] = srv.URL
	}
	return o
}

const multiShared = `"name":"grup","dataset":{"input_tokens":40,"output_tokens":16},
	"load":{"levels":[1,2],"requests_per_stage":6,"warmup":0},"slo":{"ttft_ms":1000,"tpot_ms":50},
	"prometheus":{"enabled":false},"local_gpu":false`

func multiConfig(t *testing.T, parallel bool, urlA, urlB string) string {
	cfg := filepath.Join(t.TempDir(), "multi.json")
	os.WriteFile(cfg, []byte(fmt.Sprintf(`{%s, "parallel": %v, "targets": [
		{"name":"Llama 8B","endpoint":{"type":"url","url":"%s"}},
		{"name":"Qwen 7B","endpoint":{"type":"url","url":"%s"},"model":"qwen","slo":{"ttft_ms":500}}]}`,
		multiShared, parallel, urlA, urlB)), 0o644)
	return cfg
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func TestParseMulti(t *testing.T) {
	mc, ok, err := parseMulti([]byte(fmt.Sprintf(`{%s, "targets": [
		{"name":"a","endpoint":{"type":"url","url":"http://a"}},
		{"name":"b","endpoint":{"type":"url","url":"http://b"},"model":"qwen","slo":{"ttft_ms":500},"load":{"levels":[4]}},
		{"name":"b!","endpoint":{"type":"service","name":"s","namespace":"models","port":80}},
		{"endpoint":{"type":"url","url":"http://d"}}]}`, multiShared)))
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	a, b := mc.Targets[0], mc.Targets[1]
	if a.Model != "" || a.SLO.TTFTms != 1000 || b.Model != "qwen" || b.SLO.TTFTms != 500 || b.SLO.TPOTms != 50 {
		t.Errorf("override: a=%+v %+v b=%+v %+v", a.Model, a.SLO, b.Model, b.SLO)
	}
	if fmt.Sprint(b.Load.Levels) != "[4]" || b.Load.RequestsPerStage != 6 || a.Dataset.OutputTokens != 16 {
		t.Errorf("load/dataset merge: %+v %+v", b.Load, a.Dataset)
	}
	if fmt.Sprint(mc.Slugs) != "[a b b-2 hedef-4]" || mc.Targets[3].Name != "hedef-4" || mc.Name != "grup" {
		t.Errorf("names: %v %q %q", mc.Slugs, mc.Targets[3].Name, mc.Name)
	}
	if _, ok, err := parseMulti([]byte(`{"endpoint":{"type":"url","url":"http://a"}}`)); ok || err != nil {
		t.Error("config without targets must stay a normal config", ok, err)
	}

	var nine []string
	for i := range 9 {
		nine = append(nine, fmt.Sprintf(`{"name":"t%d","endpoint":{"type":"url","url":"http://a"}}`, i))
	}
	for _, bad := range []string{
		`{"targets":[` + strings.Join(nine, ",") + `]}`,
		`{"targets":[]}`,
		`{"targets":[{"name":"x"}]}`,
		`{"targets":[{"endpoint":{"type":"url","url":"http://a"},"prometheus":{}}]}`,
		`{"targets":[{"name":"x","endpoint":{"type":"url","url":"http://a"}},{"name":"x","endpoint":{"type":"url","url":"http://b"}}]}`,
		`{"parallel":"yes","targets":[{"endpoint":{"type":"url","url":"http://a"}}]}`,
		`{"targets":[{"endpoint":{"type":"nope"}}]}`,
	} {
		if _, ok, err := parseMulti([]byte(bad)); !ok || err == nil {
			t.Errorf("must be rejected: %s", bad[:min(len(bad), 80)])
		}
	}
	// exit code 2 for an invalid multi config
	cfg := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(cfg, []byte(`{"targets":[{"name":"x"}]}`), 0o644)
	if c := runCLI(cfg, t.TempDir(), ""); c != 2 {
		t.Errorf("invalid targets: exit %d, 2 expected", c)
	}
}

func TestMultiCLISequential(t *testing.T) {
	o := newOverlapMocks(t)
	out := filepath.Join(t.TempDir(), "out")
	if c := runCLI(multiConfig(t, false, o.urls[0], o.urls[1]), out, ""); c != 0 {
		t.Fatalf("exit %d", c)
	}
	if o.overlap.Load() {
		t.Error("sequential targets overlapped")
	}
	var sum GroupSummary
	readJSON(t, filepath.Join(out, "summary.json"), &sum)
	if len(sum.Targets) != 2 || sum.Parallel || sum.Name != "grup" {
		t.Fatalf("summary: %+v", sum)
	}
	for _, tr := range sum.Targets {
		if tr.Status != "done" || tr.PeakOutTokPerS == nil {
			t.Errorf("target: %+v", tr)
		}
	}
	var a, b Run
	readJSON(t, filepath.Join(out, "Llama-8B.json"), &a)
	readJSON(t, filepath.Join(out, "Qwen-7B.json"), &b)
	if a.Group == nil || a.Group.ID != sum.ID || a.Group.Parallel || len(a.Group.Targets) != 2 || len(a.Stages) != 2 {
		t.Errorf("run a: group=%+v stages=%d", a.Group, len(a.Stages))
	}
	if b.Resolved.Model != "qwen" || b.Config.SLO.TTFTms != 500 || a.Resolved.Model != "mock-model" {
		t.Errorf("override not applied: %s %v %s", b.Resolved.Model, b.Config.SLO, a.Resolved.Model)
	}
	if h, err := os.ReadFile(filepath.Join(out, "comparison.html")); err != nil || !strings.Contains(string(h), "Qwen 7B") {
		t.Errorf("comparison.html: %v", err)
	}
}

func TestMultiCLIParallel(t *testing.T) {
	o := newOverlapMocks(t)
	out := filepath.Join(t.TempDir(), "out")
	if c := runCLI(multiConfig(t, true, o.urls[0], o.urls[1]), out, ""); c != 0 {
		t.Fatalf("exit %d", c)
	}
	if !o.overlap.Load() {
		t.Error("parallel targets did not overlap")
	}
	var a Run
	readJSON(t, filepath.Join(out, "Llama-8B.json"), &a)
	if a.Status != "done" || a.Group == nil || !a.Group.Parallel || len(a.Warnings) == 0 || !strings.Contains(a.Warnings[0], "aynı anda") {
		t.Errorf("parallel run: %s %+v %v", a.Status, a.Group, a.Warnings)
	}
}

func TestMultiCLIFailedTarget(t *testing.T) {
	o := newOverlapMocks(t)
	out := filepath.Join(t.TempDir(), "out")
	if c := runCLI(multiConfig(t, false, o.urls[0], "http://127.0.0.1:1"), out, ""); c != 1 {
		t.Fatalf("exit %d, 1 expected", c)
	}
	var sum GroupSummary
	readJSON(t, filepath.Join(out, "summary.json"), &sum)
	if sum.Targets[0].Status != "done" || sum.Targets[1].Status != "failed" || sum.Targets[1].Error == "" {
		t.Errorf("summary: %+v", sum.Targets)
	}
}

func TestServeGroup(t *testing.T) {
	o := newOverlapMocks(t)
	s, _ := newServer(t.TempDir())
	body := fmt.Sprintf(`{%s, "targets": [{"name":"a","endpoint":{"type":"url","url":"%s"}},{"name":"b","endpoint":{"type":"url","url":"%s"}}]}`,
		multiShared, o.urls[0], o.urls[1])

	t.Setenv("IBENCH_NAMESPACES", "models")
	bad := strings.Replace(body, `{"type":"url","url":"`+o.urls[1]+`"}`, `{"type":"service","name":"x","namespace":"other"}`, 1)
	if w := do(s, "POST", "/api/runs", bad, nil); w.Code != 403 {
		t.Fatalf("namespace of a target not checked: %d %s", w.Code, w.Body)
	}

	w := do(s, "POST", "/api/runs", body, nil)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var res struct{ ID, Group string }
	json.Unmarshal(w.Body.Bytes(), &res)
	if res.Group == "" || res.ID != res.Group+"-1" {
		t.Fatalf("reply: %s", w.Body)
	}
	if w := do(s, "POST", "/api/runs", body, nil); w.Code != 409 {
		t.Errorf("second start while the group runs: %d", w.Code)
	}
	if w := do(s, "DELETE", "/api/runs/"+res.Group+"-2", "", nil); w.Code != 409 {
		t.Errorf("delete of a queued group member: %d", w.Code)
	}
	for i := 0; i < 200; i++ {
		if _, busy := s.active(res.ID); !busy {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	var list []struct {
		ID, Status string
		Group      *RunGroup
	}
	json.Unmarshal(do(s, "GET", "/api/runs", "", nil).Body.Bytes(), &list)
	if len(list) != 2 {
		t.Fatalf("list: %+v", list)
	}
	for _, it := range list {
		if it.Status != "done" || it.Group == nil || it.Group.ID != res.Group || it.Group.Parallel {
			t.Errorf("item: %+v %+v", it, it.Group)
		}
	}
	if w := do(s, "GET", "/api/compare?ids="+res.Group+"-1,"+res.Group+"-2", "", nil); w.Code != 200 {
		t.Errorf("compare group: %d", w.Code)
	}
}

// The same model with thinking on and off: extra_body per target, merged onto the shared one.
func TestTargetExtraBody(t *testing.T) {
	mc, ok, err := parseMulti([]byte(`{"extra_body":{"temperature":0},"targets":[
		{"name":"acik","endpoint":{"type":"url","url":"http://h:8000"}},
		{"name":"kapali","endpoint":{"type":"url","url":"http://h:8000"},"extra_body":{"chat_template_kwargs":{"enable_thinking":false}}}]}`))
	if !ok || err != nil {
		t.Fatal(err)
	}
	a, b := mc.Targets[0].ExtraBody, mc.Targets[1].ExtraBody
	if a["chat_template_kwargs"] != nil || b["temperature"] != float64(0) || b["chat_template_kwargs"].(map[string]any)["enable_thinking"] != false {
		t.Fatalf("%v / %v", a, b)
	}
}
