package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const sweepBase = `{
  "server": {"image":"vllm/vllm-openai:latest","model_path":"/models/q","model_name":"Qwen/Q",
             "base_args":["--max-model-len","4096","--max-num-seqs","999"]},
  %s
  "bench": {"dataset":{"input_tokens":200,"output_tokens":20},
            "load":{"levels":[1,16],"requests_per_stage":32,"warmup":1},
            "slo":{"ttft_ms":150,"tpot_ms":50},"prometheus":{"enabled":false},"local_gpu":false}
}`

func TestSweepMatrixAndValidation(t *testing.T) {
	sc, err := parseSweepConfig([]byte(fmt.Sprintf(sweepBase, `"matrix":{"--max-num-seqs":[32,64],"--max-num-batched-tokens":[4096,"8192"]},
		"variants":[{"name":"manual","args":["--enforce-eager"]}],`)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, v := range sc.Variants {
		names = append(names, v.Name)
	}
	want := []string{"manual",
		"max-num-batched-tokens=4096_max-num-seqs=32", "max-num-batched-tokens=4096_max-num-seqs=64",
		"max-num-batched-tokens=8192_max-num-seqs=32", "max-num-batched-tokens=8192_max-num-seqs=64"}
	if !slices.Equal(names, want) {
		t.Fatalf("variants %v", names)
	}
	if !slices.Equal(sc.Variants[1].Args, []string{"--max-num-batched-tokens", "4096", "--max-num-seqs", "32"}) {
		t.Fatalf("args %v", sc.Variants[1].Args)
	}
	if sc.Server.Runtime != "podman" || sc.Server.Port != 8000 || sc.Server.GPUs != "all" {
		t.Fatalf("defaults %+v", sc.Server)
	}

	bad := map[string]string{
		"no variants":       `"variants":[],`,
		"dup names":         `"variants":[{"name":"a"},{"name":"a"}],`,
		"bad name":          `"variants":[{"name":"a/b"}],`,
		"bad matrix key":    `"matrix":{"max-num-seqs":[1]},`,
		"empty matrix":      `"matrix":{"--x":[]},`,
		"too many":          `"matrix":{"--a":[1,2,3],"--b":[1,2,3]},`,
		"unknown field":     `"variants":[{"name":"a"}], "variantz": 1,`,
		"unknown top-level": `"variants":[{"name":"a"}], "bench_typo": 1,`,
	}
	for what, extra := range bad {
		if _, err := parseSweepConfig([]byte(fmt.Sprintf(sweepBase, extra))); err == nil {
			t.Errorf("%s must be rejected", what)
		}
	}
	// the bench block is validated up front (level 0 is invalid), before any container starts
	badBench := strings.Replace(fmt.Sprintf(sweepBase, `"variants":[{"name":"a"}],`), `"levels":[1,16]`, `"levels":[0]`, 1)
	if _, err := parseSweepConfig([]byte(badBench)); err == nil || !strings.Contains(err.Error(), "bench") {
		t.Errorf("bench validation: %v", err)
	}
}

func TestRunArgs(t *testing.T) {
	s := SweepServer{Runtime: "podman", Image: "img", Name: "c1", Port: 8123, GPUs: "all", ModelPath: "/m", ModelName: "N",
		BaseArgs: []string{"--max-num-seqs", "999"}, ExtraRunArgs: []string{"--ipc=host"}}
	v := SweepVariant{Name: "v", Args: []string{"--max-num-seqs", "64"}}
	got := strings.Join(s.runArgs(v), " ")
	want := "run -d --name c1 --device nvidia.com/gpu=all -p 8123:8000 -v /m:/model:ro --ipc=host img --model /model " +
		"--served-model-name N --host 0.0.0.0 --port 8000 --max-num-seqs 999 --max-num-seqs 64"
	if got != want {
		t.Fatalf("podman:\n got %s\nwant %s", got, want)
	}
	s.Runtime, s.GPUs = "docker", "0"
	if got := strings.Join(s.runArgs(v), " "); !strings.Contains(got, "--gpus 0 ") || strings.Contains(got, "--device") {
		t.Fatalf("docker: %s", got)
	}
}

// fakeRuntime "starts" the built-in mock server with max_num_seqs taken from the variant args.
type fakeRuntime struct {
	mu       sync.Mutex
	srv      *httptest.Server
	started  []string
	removed  int
	deadOn   string // variant name whose container exits right after start
	startErr string // variant name whose `run` fails
	cur      string
}

func (f *fakeRuntime) Start(_ context.Context, _ SweepServer, v SweepVariant) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.srv != nil {
		f.srv.Close()
		f.srv = nil
	}
	f.cur = v.Name
	f.started = append(f.started, v.Name)
	if v.Name == f.startErr {
		return fmt.Errorf("port is already allocated")
	}
	m := newMock("mock-model", 1)
	for i, a := range v.Args {
		if a == "--max-num-seqs" {
			m.maxSeq, _ = strconv.Atoi(v.Args[i+1])
		}
	}
	f.srv = httptest.NewServer(m.handler())
	return nil
}
func (f *fakeRuntime) Alive(context.Context, string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.srv != nil && f.cur != f.deadOn
}
func (f *fakeRuntime) Logs(context.Context, string, int) string {
	return "INFO [kv_cache_utils.py:1147] GPU KV cache size: 164,132 tokens, Maximum concurrency 40x\nCUDA out of memory"
}
func (f *fakeRuntime) Remove(context.Context, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed++
	if f.srv != nil {
		f.srv.Close()
		f.srv = nil
	}
}
func (f *fakeRuntime) URL(SweepServer) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.srv == nil {
		return "http://127.0.0.1:1"
	}
	return f.srv.URL
}

func TestSweepEndToEnd(t *testing.T) {
	sweepPoll = 10 * time.Millisecond
	defer func() { sweepPoll = 2 * time.Second }()
	sc, err := parseSweepConfig([]byte(fmt.Sprintf(sweepBase, `"variants":[
		{"name":"seqs-4","args":["--max-num-seqs","4"]},
		{"name":"broken-start","args":["--max-num-seqs","8"]},
		{"name":"dies","args":["--max-num-seqs","8"]},
		{"name":"seqs-32","args":["--max-num-seqs","32"]}],`)))
	if err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{startErr: "broken-start", deadOn: "dies"}
	out := filepath.Join(t.TempDir(), "out")
	sum, err := runSweep(context.Background(), sc, rt, out, t.TempDir(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Results) != 4 || !slices.Equal(rt.started, []string{"seqs-4", "broken-start", "dies", "seqs-32"}) {
		t.Fatalf("results %d, started %v", len(sum.Results), rt.started)
	}
	st := map[string]SweepResult{}
	for _, r := range sum.Results {
		st[r.Variant.Name] = r
	}
	if st["broken-start"].Status != "failed" || !strings.Contains(st["broken-start"].Error, "already allocated") {
		t.Fatalf("broken-start: %+v", st["broken-start"])
	}
	if st["dies"].Status != "failed" || !strings.Contains(st["dies"].Error, "konteyner çıktı") || !strings.Contains(st["dies"].Error, "out of memory") {
		t.Fatalf("dies must report the container logs: %+v", st["dies"])
	}
	for _, n := range []string{"seqs-4", "seqs-32"} {
		r := st[n]
		if r.Status != "done" || r.KVTokens == nil || *r.KVTokens != 164132 || r.PeakOutTokPerS == nil {
			t.Fatalf("%s: %+v", n, r)
		}
	}
	// 16 concurrent requests exceed 4 slots, so queueing breaks the 150 ms TTFT SLO; 32 slots hold.
	if r := st["seqs-4"]; r.RecLevel == nil || *r.RecLevel != 1 {
		t.Fatalf("seqs-4 recommendation: %+v", r)
	}
	if r := st["seqs-32"]; r.RecLevel == nil || *r.RecLevel != 16 {
		t.Fatalf("seqs-32 recommendation: %+v", r)
	}
	if sum.Best != "seqs-32" {
		t.Fatalf("best %q", sum.Best)
	}
	if rt.removed < 4 || rt.srv != nil {
		t.Fatalf("containers must be removed after every variant: removed=%d", rt.removed)
	}

	// outputs: summary.json, one run per finished variant, comparison report with exactly those runs
	var disk SweepSummary
	b, err := os.ReadFile(filepath.Join(out, "summary.json"))
	if err != nil || json.Unmarshal(b, &disk) != nil || disk.Best != "seqs-32" {
		t.Fatalf("summary.json: %v %s", err, b)
	}
	for _, n := range []string{"seqs-4.json", "seqs-32.json"} {
		if _, err := os.Stat(filepath.Join(out, n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "broken-start.json")); err == nil {
		t.Fatal("failed variants must not leave a run file")
	}
	html, err := os.ReadFile(filepath.Join(out, "comparison.html"))
	if err != nil || strings.Count(string(html), `"name":"seqs-`) < 2 {
		t.Fatalf("comparison.html: %v", err)
	}
	var buf strings.Builder
	printSweep(&buf, sum)
	if !strings.Contains(buf.String(), "seqs-32") || !strings.Contains(buf.String(), "← öneri") {
		t.Fatal(buf.String())
	}
}

func TestSweepCancelRemovesContainer(t *testing.T) {
	sweepPoll = 10 * time.Millisecond
	defer func() { sweepPoll = 2 * time.Second }()
	sc, err := parseSweepConfig([]byte(fmt.Sprintf(sweepBase, `"variants":[{"name":"a","args":["--max-num-seqs","4"]},{"name":"b"}],`)))
	if err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel) // during the first variant's benchmark
	sum, err := runSweep(ctx, sc, rt, t.TempDir(), t.TempDir(), t.Logf)
	if err == nil {
		t.Fatal("cancelled sweep must return the context error")
	}
	if len(rt.started) != 1 || rt.srv != nil || rt.removed == 0 {
		t.Fatalf("started=%v removed=%d srv=%v", rt.started, rt.removed, rt.srv != nil)
	}
	if len(sum.Results) != 1 || sum.Results[0].Status != "stopped" {
		t.Fatalf("%+v", sum.Results)
	}
}
