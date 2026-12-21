package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeKube serves h as the in-cluster API server over TLS, with a fake ServiceAccount token and CA.
func fakeKube(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer SA-TOKEN" {
			w.WriteHeader(401)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("SA-TOKEN\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	oldDir, oldAPI := saDir, kubeAPI
	saDir, kubeAPI = dir, srv.URL
	t.Cleanup(func() { saDir, kubeAPI = oldDir, oldAPI })
}

func TestDiscover(t *testing.T) {
	var asked []string
	var mu sync.Mutex
	fakeKube(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/apis/serving.kserve.io/v1beta1/namespaces/models/inferenceservices":
			io.WriteString(w, `{"items":[
				{"metadata":{"name":"qwen"},"status":{"url":"https://qwen-models.apps.x","address":{"url":"http://qwen-predictor.models.svc.cluster.local"},
				 "conditions":[{"type":"PredictorReady","status":"True"},{"type":"Ready","status":"True"}]}},
				{"metadata":{"name":"llama"},"status":{"conditions":[{"type":"Ready","status":"False"}]}}]}`)
		case "/api/v1/namespaces/models/services":
			io.WriteString(w, `{"items":[
				{"metadata":{"name":"qwen-predictor","labels":{"serving.kserve.io/inferenceservice":"qwen"}},"spec":{"ports":[{"name":"http","port":80}]}},
				{"metadata":{"name":"plain-vllm"},"spec":{"ports":[{"name":"metrics","port":9090},{"name":"http","port":8000}]}},
				{"metadata":{"name":"postgres"},"spec":{"ports":[{"name":"pg","port":5432}]}}]}`)
		case "/apis/route.openshift.io/v1/namespaces/models/routes":
			w.WriteHeader(403) // no route permission: a warning, the other kinds still show
		default: // other namespace: KServe not installed
			w.WriteHeader(404)
		}
	})

	d := discover(context.Background(), []string{"models"})
	kinds := map[string]Candidate{}
	for _, c := range d.Items {
		kinds[c.Kind+"/"+c.Name] = c
	}
	if len(d.Items) != 4 || kinds["Service/postgres"].Name != "" {
		t.Fatalf("items %+v", d.Items)
	}
	q := kinds["InferenceService/qwen"]
	if q.Ready == nil || !*q.Ready || q.Endpoint.Type != "url" || q.Endpoint.URL != "http://qwen-predictor.models.svc.cluster.local" {
		t.Fatalf("qwen %+v", q)
	}
	if l := kinds["InferenceService/llama"]; *l.Ready || l.Endpoint.Type != "service" || l.Endpoint.Name != "llama-predictor" || l.Endpoint.Port != 80 {
		t.Fatalf("llama %+v", l)
	}
	if p := kinds["Service/plain-vllm"]; p.Endpoint.Port != 8000 || p.Endpoint.Type != "service" {
		t.Fatalf("plain-vllm %+v", p)
	}
	if len(d.Warnings) != 1 || !strings.Contains(d.Warnings[0], "yetki yok") {
		t.Fatalf("warnings %v", d.Warnings)
	}

	// HTTP: IBENCH_NAMESPACES limits the namespaces; names are validated before any API call
	s, _ := newServer(t.TempDir())
	t.Setenv("IBENCH_NAMESPACES", "models,other")
	asked = nil
	if w := do(s, "GET", "/api/discover?namespace=secret-ns", "", nil); w.Code != 403 || len(asked) != 0 {
		t.Fatalf("not allowed namespace: %d %s %v", w.Code, w.Body, asked)
	}
	if w := do(s, "GET", "/api/discover?namespace=Bad_NS", "", nil); w.Code != 400 {
		t.Fatalf("invalid namespace: %d", w.Code)
	}
	w := do(s, "GET", "/api/discover", "", nil)
	var got Discovery
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !slices.Equal(got.Namespaces, []string{"models", "other"}) || len(got.Items) != 4 {
		t.Fatalf("all allowed: %d %s", w.Code, w.Body)
	}
	t.Setenv("IBENCH_NAMESPACES", "")
	if w := do(s, "GET", "/api/discover", "", nil); w.Code != 400 {
		t.Fatalf("namespace required without allow-list: %d", w.Code)
	}
	t.Setenv("IBENCH_TOKEN", "tok")
	if w := do(s, "GET", "/api/discover?namespace=models", "", nil); w.Code != 401 {
		t.Fatalf("IBENCH_TOKEN must guard /api/discover: %d", w.Code)
	}
	t.Setenv("IBENCH_TOKEN", "")

	saDir = t.TempDir() // no token: outside the cluster
	if w := do(s, "GET", "/api/discover?namespace=models", "", nil); w.Code != 400 || !strings.Contains(w.Body.String(), "küme dışında") {
		t.Fatalf("outside cluster: %d %s", w.Code, w.Body)
	}
}

// fakeDeployment is a Deployment with one vLLM container whose rollout finishes at once, except for
// args with "--fail" (ProgressDeadlineExceeded) or "--hang" (never ready).
type fakeDeployment struct {
	mu      sync.Mutex
	gen     int64
	args    []string
	patches []string // JSON patch bodies in order
}

func (f *fakeDeployment) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/apps/v1/namespaces/models/deployments/vllm" {
			w.WriteHeader(404)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == "PATCH" {
			if r.Header.Get("Content-Type") != "application/json-patch+json" {
				t.Errorf("content type %q", r.Header.Get("Content-Type"))
			}
			b, _ := io.ReadAll(r.Body)
			f.patches = append(f.patches, string(b))
			var ops []struct {
				Op, Path string
				Value    json.RawMessage
			}
			json.Unmarshal(b, &ops)
			if ops[0].Op != "test" || ops[0].Path != "/spec/template/spec/containers/1/name" || string(ops[0].Value) != `"vllm"` {
				t.Errorf("first op must test the container name: %s", b)
			}
			f.args = nil
			json.Unmarshal(ops[1].Value, &f.args)
			f.gen++
		}
		obs, cond := f.gen, `{"type":"Progressing","status":"True","reason":"NewReplicaSetAvailable"}`
		if slices.Contains(f.args, "--fail") {
			cond = `{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded","message":"ReplicaSet has timed out progressing."}`
		}
		upd := 1
		if slices.Contains(f.args, "--hang") {
			upd = 0
		}
		args, _ := json.Marshal(f.args)
		fmt.Fprintf(w, `{"metadata":{"generation":%d},"spec":{"replicas":1,"template":{"spec":{"containers":[{"name":"proxy"},{"name":"vllm","args":%s}]}}},
			"status":{"observedGeneration":%d,"replicas":1,"updatedReplicas":%d,"availableReplicas":%d,"conditions":[%s]}}`, f.gen, args, obs, upd, upd, cond)
	}
}

const ocpSweep = `{
  "server": {"runtime":"openshift","kind":"Deployment","name":"vllm","namespace":"models","container":"vllm","ready_timeout_s":2,
             "base_args":["--gpu-memory-utilization","0.9"]},
  %s
  "bench": {"endpoint":{"type":"url","url":"%s"},"dataset":{"input_tokens":50,"output_tokens":10},
            "load":{"levels":[1],"requests_per_stage":4,"warmup":1},"prometheus":{"enabled":false},"local_gpu":false}
}`

func TestOpenShiftSweepPatchRestore(t *testing.T) {
	sweepPoll = 10 * time.Millisecond
	defer func() { sweepPoll = 2 * time.Second }()
	mock := httptest.NewServer(newMock("mock-model", 1).handler())
	defer mock.Close()
	f := &fakeDeployment{gen: 7, args: []string{"--model", "/m", "--max-num-seqs", "256", "--enable-prefix-caching"}}
	fakeKube(t, f.handler(t))
	orig := slices.Clone(f.args)

	sc, err := parseSweepConfig([]byte(fmt.Sprintf(ocpSweep, `"matrix":{"--enable-prefix-caching":[true,false]},
		"variants":[{"name":"seqs-64","args":["--max-num-seqs","64"]},{"name":"broken","args":["--fail"]}],`, mock.URL)))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := newOpenShiftRuntime(context.Background(), sc.Server)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rt.Orig, orig) {
		t.Fatalf("orig %v", rt.Orig)
	}
	sum, err := runSweep(context.Background(), sc, rt, t.TempDir(), t.TempDir(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]string{}
	for _, r := range sum.Results {
		status[r.Variant.Name] = r.Status
	}
	if status["seqs-64"] != "done" || status["broken"] != "failed" || status["enable-prefix-caching=true"] != "done" || status["enable-prefix-caching=false"] != "done" {
		t.Fatalf("status %v", status)
	}
	if sweepExit(sum, nil) != 1 {
		t.Fatal("a failed variant must give exit code 1")
	}
	// one patch per variant in order, then exactly one restore of the original args
	want := [][]string{
		{"--model", "/m", "--enable-prefix-caching", "--gpu-memory-utilization", "0.9", "--max-num-seqs", "64"}, // replaced = removed, then appended
		{"--model", "/m", "--max-num-seqs", "256", "--enable-prefix-caching", "--gpu-memory-utilization", "0.9", "--fail"},
		{"--model", "/m", "--max-num-seqs", "256", "--gpu-memory-utilization", "0.9", "--enable-prefix-caching"},
		{"--model", "/m", "--max-num-seqs", "256", "--gpu-memory-utilization", "0.9"},
		orig,
	}
	if len(f.patches) != len(want) {
		t.Fatalf("%d patches: %v", len(f.patches), f.patches)
	}
	for i, p := range f.patches {
		var ops []struct{ Value []string }
		json.Unmarshal([]byte(p), &ops)
		if !slices.Equal(ops[1].Value, want[i]) {
			t.Errorf("patch %d: %v, want %v", i, ops[1].Value, want[i])
		}
	}
	if !slices.Equal(f.args, orig) {
		t.Fatalf("args not restored: %v", f.args)
	}
	if b, _ := json.Marshal(sum); !strings.Contains(string(b), "ProgressDeadlineExceeded") && !strings.Contains(string(b), "ilerlemiyor") {
		t.Fatalf("failure reason missing: %s", b)
	}
}

// Ctrl-C while waiting for a rollout still restores the original args.
func TestOpenShiftSweepCancelRestores(t *testing.T) {
	sweepPoll = 10 * time.Millisecond
	defer func() { sweepPoll = 2 * time.Second }()
	f := &fakeDeployment{gen: 1, args: []string{"--max-num-seqs", "256"}}
	fakeKube(t, f.handler(t))
	sc, err := parseSweepConfig([]byte(fmt.Sprintf(ocpSweep, `"variants":[{"name":"hang","args":["--hang"]},{"name":"b"}],`, "http://127.0.0.1:1")))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := newOpenShiftRuntime(context.Background(), sc.Server)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	sum, err := runSweep(ctx, sc, rt, t.TempDir(), t.TempDir(), t.Logf)
	if err == nil || len(sum.Results) != 1 || sum.Results[0].Status != "stopped" {
		t.Fatalf("err %v results %+v", err, sum.Results)
	}
	if len(f.patches) != 2 || !slices.Equal(f.args, []string{"--max-num-seqs", "256"}) {
		t.Fatalf("patches %v args %v", f.patches, f.args)
	}
}

// An InferenceService on a ServingRuntime keeps its args in spec.predictor.model.args; without args the
// restore removes the field again.
func TestOpenShiftInferenceServiceModelArgs(t *testing.T) {
	sweepPoll = 10 * time.Millisecond
	defer func() { sweepPoll = 2 * time.Second }()
	var patches []string
	gen := 3
	fakeKube(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PATCH" {
			b, _ := io.ReadAll(r.Body)
			patches = append(patches, string(b))
			gen++
		}
		fmt.Fprintf(w, `{"metadata":{"generation":%d},"spec":{"predictor":{"model":{"runtime":"vllm","modelFormat":{"name":"vLLM"}}}},
			"status":{"observedGeneration":%d,"conditions":[{"type":"Ready","status":"True"}]}}`, gen, gen)
	})
	rt, err := newOpenShiftRuntime(context.Background(), SweepServer{Kind: "InferenceService", Name: "qwen", Namespace: "models", ReadyTimeoutS: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(context.Background(), rt.s, SweepVariant{Args: []string{"--max-num-seqs", "8"}}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(patches) != 2 || patches[0] != `[{"op":"add","path":"/spec/predictor/model/args","value":["--max-num-seqs","8"]}]` ||
		patches[1] != `[{"op":"remove","path":"/spec/predictor/model/args"}]` {
		t.Fatalf("patches %v", patches)
	}
}

func TestMatrixBooleansAndMergeFlags(t *testing.T) {
	m := map[string][]json.RawMessage{"--enable-prefix-caching": {json.RawMessage("true"), json.RawMessage("false")}}
	vs, err := expandMatrix(m, false)
	if err != nil || len(vs) != 2 || !slices.Equal(vs[0].Args, []string{"--enable-prefix-caching"}) || len(vs[1].Args) != 0 ||
		!slices.Equal(vs[1].Unset, []string{"--enable-prefix-caching"}) || vs[0].Name != "enable-prefix-caching=true" {
		t.Fatalf("%+v %v", vs, err)
	}
	vs, _ = expandMatrix(m, true)
	if !slices.Equal(vs[1].Args, []string{"--no-enable-prefix-caching"}) {
		t.Fatalf("negate: %+v", vs[1])
	}
	base := []string{"--max-num-seqs=99", "--enable_prefix_caching", "--max-model-len", "4096", "--no-enable-prefix-caching", "--dtype", "bf16"}
	got := mergeFlags(base, SweepVariant{Args: []string{"--max-num-seqs", "8"}, Unset: []string{"--enable-prefix-caching"}})
	if want := []string{"--max-model-len", "4096", "--dtype", "bf16", "--max-num-seqs", "8"}; !slices.Equal(got, want) {
		t.Fatalf("merge %v", got)
	}
	s := SweepServer{Runtime: "podman", Name: "c", Port: 1, GPUs: "all", BaseArgs: []string{"--enable-prefix-caching"}}
	if a := strings.Join(s.runArgs(vs[1]), " "); strings.Contains(a, " --enable-prefix-caching") || !strings.HasSuffix(a, "--no-enable-prefix-caching") {
		t.Fatalf("podman args %s", a)
	}
	if _, err := parseSweepConfig([]byte(fmt.Sprintf(sweepBase, `"variants":[{"name":"a","unset":["x"]}],`))); err == nil {
		t.Fatal("unset without -- must be rejected")
	}
	bad := map[string]string{
		"kind":      `{"server":{"runtime":"openshift","kind":"Pod","name":"a","namespace":"b"},"variants":[{"name":"a"}],"bench":{"endpoint":{"type":"url","url":"http://x"}}}`,
		"namespace": `{"server":{"runtime":"openshift","kind":"Deployment","name":"a","namespace":"B_x"},"variants":[{"name":"a"}],"bench":{"endpoint":{"type":"url","url":"http://x"}}}`,
		"endpoint":  `{"server":{"runtime":"openshift","kind":"Deployment","name":"a","namespace":"b"},"variants":[{"name":"a"}],"bench":{}}`,
	}
	for what, b := range bad {
		if _, err := parseSweepConfig([]byte(b)); err == nil {
			t.Errorf("%s must be rejected", what)
		}
	}
}

func TestSweepExit(t *testing.T) {
	ok := &SweepSummary{Results: []SweepResult{{Status: "done"}, {Status: "done"}}}
	if sweepExit(ok, nil) != 0 || sweepExit(ok, fmt.Errorf("restore")) != 1 || sweepExit(&SweepSummary{}, nil) != 1 || sweepExit(nil, nil) != 1 {
		t.Fatal("exit codes")
	}
	ok.Results[1].Status = "stopped"
	if sweepExit(ok, nil) != 1 {
		t.Fatal("stopped variant")
	}
}

func TestMetricsExport(t *testing.T) {
	s, _ := newServer(t.TempDir())
	stage := func(level, tok, ttft float64) string {
		return fmt.Sprintf(`{"level":%g,"requests":10,"ok":10,"errors":0,"out_tok_per_s":%g,"ttft":{"p95":%g},"tpot":{"p95":10}}`, level, tok, ttft)
	}
	write := func(id, name, model, status, finished, labels string, stages ...string) {
		b := fmt.Sprintf(`{"id":%q,"name":%q,"status":%q,"created":"2026-12-01T00:00:00+00:00","finished":%q,
			"config":{"model":"","labels":%s,"slo":{"ttft_ms":1000,"tpot_ms":50},"load":{"mode":"concurrency"}},
			"resolved":{"model":%q},"stages":[%s]}`, id, name, status, finished, labels, model, strings.Join(stages, ","))
		os.WriteFile(filepath.Join(s.runsDir(), id+".json"), []byte(b), 0o644)
	}
	write("old", "nightly", "qwen", "done", "2026-12-01T01:00:00+00:00", `{}`, stage(1, 100, 50))
	write("new", "nightly", "qwen", "done", "2026-12-02T01:00:00+00:00", `{"gpu":"H100","a.b":"x\"y\\z\nw","run":"r"}`,
		stage(1, 100, 50), stage(8, 700, 900), stage(16, 900, 3000))
	write("other", `we"ird`, "llama", "done", "2026-12-02T02:00:00+00:00", `null`, stage(1, 50, 5000))
	write("live", "nightly", "qwen", "running", "", `{}`, stage(1, 1, 1))

	w := do(s, "GET", "/metrics", "", nil)
	body := w.Body.String()
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("%d %s", w.Code, w.Header())
	}
	for _, want := range []string{
		"# TYPE ibench_slo_capacity_level gauge\n",
		`ibench_slo_capacity_level{run="new",name="nightly",model="qwen",a_b="x\"y\\z\nw",gpu="H100",label_run="r"} 8` + "\n",
		`ibench_out_tok_per_s_at_slo{run="new",name="nightly",model="qwen",a_b="x\"y\\z\nw",gpu="H100",label_run="r"} 700` + "\n",
		`ibench_peak_out_tok_per_s{run="new",`, `} 900` + "\n",
		`ibench_ttft_p95_ms_at_slo{run="new",`, `} 900` + "\n",
		`ibench_run_timestamp_seconds{run="new",`, `} 1.7961732e+09` + "\n",
		`ibench_slo_capacity_level{run="other",name="we\"ird",model="llama"} 0` + "\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in\n%s", want, body)
		}
	}
	if strings.Contains(body, `run="old"`) || strings.Contains(body, `run="live"`) || strings.Contains(body, `ibench_ttft_p95_ms_at_slo{run="other"`) {
		t.Fatalf("only the newest finished run per name+model; no TTFT without SLO level:\n%s", body)
	}
	if n := strings.Count(body, "# HELP "); n != 5 {
		t.Fatalf("%d HELP lines", n)
	}
	t.Setenv("IBENCH_TOKEN", "tok")
	if w := do(s, "GET", "/metrics", "", nil); w.Code != 401 {
		t.Fatalf("IBENCH_TOKEN must guard /metrics: %d", w.Code)
	}
	if w := do(s, "GET", "/metrics", "", http.Header{"Authorization": {"Bearer tok"}}); w.Code != 200 {
		t.Fatalf("bearer token: %d", w.Code)
	}
}

// -o nightly-{id}.json (CronJob, Tekton): a new dated file per run, and its name is the run id the UI lists.
func TestRunCLIIDPlaceholder(t *testing.T) {
	mock := httptest.NewServer(newMock("mock-model", 1).handler())
	defer mock.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.json")
	os.WriteFile(cfg, []byte(`{"endpoint":{"type":"url","url":"`+mock.URL+`"},"dataset":{"input_tokens":20,"output_tokens":5},
		"load":{"levels":[1],"requests_per_stage":2,"warmup":0},"prometheus":{"enabled":false},"local_gpu":false}`), 0o644)
	if code := runCLI(cfg, filepath.Join(dir, "nightly-{id}.json"), ""); code != 0 {
		t.Fatalf("exit %d", code)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "nightly-2*.json"))
	if len(files) != 1 {
		t.Fatalf("files %v", files)
	}
	if r, err := readRun(files[0]); err != nil || r.ID+".json" != filepath.Base(files[0]) {
		t.Fatalf("file %s: %+v %v", files[0], r, err)
	}
}
