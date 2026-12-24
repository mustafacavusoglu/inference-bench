package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const uiRun = `{"id":"%s","name":"%s","status":"%s","created":"2026-01-02T03:04:05+00:00","config":{"model":"m1","endpoint":{"type":"url","url":"http://x","api_key":"SECRET","headers":{"X-Key":"SECRET2"}},"slo":{"ttft_ms":2000,"tpot_ms":100},"load":{"mode":"concurrency","levels":[1,2]},"labels":{"gpu":"H100"}},"stages":[{"level":1,"out_tok_per_s":50,"ttft":{"p50":120}}]}`

func putRun(t *testing.T, s *server, id, name, status string) string {
	t.Helper()
	p := filepath.Join(s.runsDir(), id+".json")
	if err := os.WriteFile(p, []byte(fmt.Sprintf(uiRun, id, name, status)), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func listIDs(t *testing.T, s *server, query string) ([]string, string) {
	t.Helper()
	w := do(s, "GET", "/api/runs"+query, "", nil)
	var items []listItem
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
		t.Fatal(err, w.Body)
	}
	ids := []string{}
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids, w.Header().Get("X-Total-Count")
}

func TestListSearchPageAndCache(t *testing.T) {
	s, _ := newServer(t.TempDir())
	for i, n := range []string{"alpha", "beta", "gamma"} {
		putRun(t, s, fmt.Sprintf("r%d", i+1), n, "done")
	}
	if ids, total := listIDs(t, s, ""); len(ids) != 3 || total != "3" || ids[0] != "r3" {
		t.Fatalf("all: %v %s", ids, total)
	}
	if ids, total := listIDs(t, s, "?q=BET"); len(ids) != 1 || ids[0] != "r2" || total != "1" {
		t.Errorf("name search: %v %s", ids, total)
	}
	for _, q := range []string{"gpu=h100", "m1"} { // label and model
		if ids, _ := listIDs(t, s, "?q="+q); len(ids) != 3 {
			t.Errorf("search %q: %v", q, ids)
		}
	}
	if ids, _ := listIDs(t, s, "?q=nobody"); len(ids) != 0 {
		t.Errorf("no match: %v", ids)
	}
	if ids, total := listIDs(t, s, "?limit=2&offset=1"); len(ids) != 2 || ids[0] != "r2" || total != "3" {
		t.Errorf("page: %v %s", ids, total)
	}
	if ids, _ := listIDs(t, s, "?limit=2&offset=9"); len(ids) != 0 {
		t.Errorf("offset past the end: %v", ids)
	}

	// the cache must notice a changed file (new mtime + size), a new file and a deleted file
	p := putRun(t, s, "r2", "renamed-run", "done")
	later := time.Now().Add(time.Hour)
	os.Chtimes(p, later, later)
	if ids, _ := listIDs(t, s, "?q=renamed"); len(ids) != 1 || ids[0] != "r2" {
		t.Errorf("changed file not picked up: %v", ids)
	}
	putRun(t, s, "r4", "delta", "failed")
	os.Remove(filepath.Join(s.runsDir(), "r1.json"))
	if ids, _ := listIDs(t, s, ""); strings.Join(ids, ",") != "r4,r3,r2" {
		t.Errorf("new/deleted file: %v", ids)
	}
	if len(s.lc.m) != 3 {
		t.Errorf("cache holds %d entries, want 3", len(s.lc.m))
	}
}

func TestCustomReportAPI(t *testing.T) {
	s, _ := newServer(t.TempDir())
	putRun(t, s, "a", "run-a", "done")
	putRun(t, s, "b", "run-b", "done")

	if w := do(s, "GET", "/api/metrics", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"key":"ttft.p95"`) {
		t.Errorf("metrics: %d %.80s", w.Code, w.Body)
	}
	ok := `{"title":"Başlık <x>","runs":["a",{"id":"b","name":"B etiketi"}],"metrics":["out_tok_per_s","ttft.p95"]}`
	w := do(s, "POST", "/api/report", ok, nil)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("report: %d %.200s", w.Code, w.Body)
	}
	html := w.Body.String()
	for _, want := range []string{`"names":["","B etiketi"]`, `"key":"ttft.p95"`, `"title":"Başlık `} {
		if !strings.Contains(html, want) {
			t.Errorf("report lacks %s", want)
		}
	}
	if strings.Contains(html, "Başlık <x>") { // markup in the title stays escaped in the embedded JSON
		t.Error("title not escaped")
	}
	nine := strings.Repeat(`"a",`, 8) + `"a"`
	for name, c := range map[string]struct {
		body string
		code int
	}{
		"unknown metric": {`{"runs":["a"],"metrics":["ttft.p96"]}`, 400},
		"duplicate":      {`{"runs":["a"],"metrics":["ttft.p95","ttft.p95"]}`, 400},
		"nine runs":      {`{"runs":[` + nine + `]}`, 400},
		"no runs":        {`{"runs":[]}`, 400},
		"unknown field":  {`{"runs":["a"],"metric":[]}`, 400},
		"not json":       {`x`, 400},
		"unknown run":    {`{"runs":["nope"]}`, 404},
		"bad id":         {`{"runs":["../a"]}`, 404},
		"eight runs":     {`{"runs":[` + strings.Repeat(`"a",`, 7) + `"b"]}`, 200},
	} {
		if w := do(s, "POST", "/api/report", c.body, nil); w.Code != c.code {
			t.Errorf("%s: %d %.120s, want %d", name, w.Code, w.Body, c.code)
		}
	}
	// state-changing: the same-origin guard covers it
	if w := do(s, "POST", "/api/report", ok, http.Header{"Sec-Fetch-Site": {"cross-site"}}); w.Code != 403 {
		t.Errorf("cross-site: %d", w.Code)
	}
}

func TestImportAndDownload(t *testing.T) {
	t.Setenv("IBENCH_BEHIND_PROXY", "1")
	s, _ := newServer(t.TempDir())
	as := func(u string) http.Header { return http.Header{"X-Forwarded-User": {u}} }
	good := fmt.Sprintf(uiRun, "cli-run", "cli", "done")

	w := do(s, "POST", "/api/runs/import", good, as("carol"))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var res struct{ ID string }
	json.Unmarshal(w.Body.Bytes(), &res)
	if res.ID == "" || res.ID == "cli-run" || !safeID.MatchString(res.ID) {
		t.Fatalf("id: %q", res.ID)
	}
	stored, _ := os.ReadFile(filepath.Join(s.runsDir(), res.ID+".json"))
	if strings.Contains(string(stored), "SECRET") || !strings.Contains(string(stored), `"owner":"carol"`) {
		t.Errorf("stored run: secrets must be scrubbed and owner set: %s", stored)
	}
	var items []listItem
	json.Unmarshal(do(s, "GET", "/api/runs", "", nil).Body.Bytes(), &items)
	if len(items) != 1 || items[0].ID != res.ID || items[0].Owner != "carol" || items[0].Name != "cli" {
		t.Errorf("list: %+v", items)
	}
	if do(s, "DELETE", "/api/runs/"+res.ID, "", as("bob")).Code != 403 {
		t.Error("owner of the import must be enforced")
	}

	// unfinished CLI file is stored as stopped; multipart upload works too
	body := strings.NewReader(`--b
Content-Disposition: form-data; name="file"; filename="run.json"
Content-Type: application/json

` + fmt.Sprintf(uiRun, "x", "partial", "running") + `
--b--
`)
	r := httptest.NewRequest("POST", "http://localhost/api/runs/import", body)
	r.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("multipart: %d %s", rec.Code, rec.Body)
	}
	var res2 struct{ ID string }
	json.Unmarshal(rec.Body.Bytes(), &res2)
	if got, _ := readRun(filepath.Join(s.runsDir(), res2.ID+".json")); got == nil || got.Status != "stopped" || len(got.Warnings) == 0 {
		t.Errorf("running import: %+v", got)
	}

	for name, bad := range map[string]string{
		"not json":      `nope`,
		"empty":         ``,
		"no stages":     `{"config":{}}`,
		"markup number": `{"config":{},"stages":[{"errors":"<img src=x onerror=alert(1)>"}]}`,
		"markup level":  `{"config":{"load":{"levels":["<b>"]}},"stages":[]}`,
		"bad status":    strings.Replace(good, `"done"`, `"<b>done</b>"`, 1),
	} {
		if w := do(s, "POST", "/api/runs/import", bad, nil); w.Code != 400 {
			t.Errorf("%s: %d %s, want 400", name, w.Code, w.Body)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(s.runsDir(), "*.json")); len(files) != 2 {
		t.Errorf("rejected imports must not be stored: %v", files)
	}
	if w := do(s, "POST", "/api/runs/import", good, http.Header{"Sec-Fetch-Site": {"cross-site"}}); w.Code != 403 {
		t.Errorf("cross-site import: %d", w.Code)
	}
	big := httptest.NewRequest("POST", "http://localhost/api/runs/import", strings.NewReader(strings.Repeat(" ", importLimit+10)))
	rec = httptest.NewRecorder()
	s.routes().ServeHTTP(rec, big)
	if rec.Code != 400 {
		t.Errorf("oversize: %d", rec.Code)
	}

	// downloads
	w = do(s, "GET", "/api/runs/"+res.ID+"/download", "", nil)
	if w.Code != 200 || w.Header().Get("Content-Disposition") != `attachment; filename="`+res.ID+`.json"` || !strings.Contains(w.Header().Get("Content-Type"), "json") {
		t.Errorf("json download: %d %v", w.Code, w.Header())
	}
	var back Run
	if json.Unmarshal(w.Body.Bytes(), &back) != nil || back.ID != res.ID {
		t.Error("download body is not the run")
	}
	w = do(s, "GET", "/api/runs/"+res.ID+"/report?download=1", "", nil)
	if w.Code != 200 || w.Header().Get("Content-Disposition") != `attachment; filename="`+res.ID+`-rapor.html"` {
		t.Errorf("report download: %d %v", w.Code, w.Header())
	}
	if w = do(s, "GET", "/api/runs/"+res.ID+"/report", "", nil); w.Header().Get("Content-Disposition") != "" {
		t.Error("plain report must not be an attachment")
	}
	if do(s, "GET", "/api/runs/nope/download", "", nil).Code != 404 {
		t.Error("missing run download")
	}
}

// The group payload that the form builds: no top-level endpoint (an api_key there would leak into every target),
// the key and model per target, shared dataset/load/slo/labels on top.
func TestFormGroupPayload(t *testing.T) {
	o := newOverlapMocks(t)
	s, _ := newServer(t.TempDir())
	body := fmt.Sprintf(`{"name":"form-grup","labels":{"gpu":"H100"},"dataset":{"type":"synthetic","input_tokens":40,"output_tokens":16},
		"load":{"mode":"concurrency","levels":[1],"requests_per_stage":4,"warmup":0},"ignore_eos":true,
		"slo":{"ttft_ms":1000,"tpot_ms":50},"prometheus":{"enabled":false,"url":"","gpu_selector":""},"local_gpu":false,"parallel":true,
		"targets":[{"name":"hedef-a","endpoint":{"type":"url","url":"%s","api_key":"KEY-A","verify_tls":true,"headers":{}},"model":""},
		           {"endpoint":{"type":"url","url":"%s","api_key":"KEY-B","verify_tls":true,"headers":{"X-T":"secret-h"}},"model":"mock-model"}]}`, o.urls[0], o.urls[1])
	w := do(s, "POST", "/api/runs", body, nil)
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
	ids, _ := listIDs(t, s, "?group="+res.Group)
	if len(ids) != 2 {
		t.Fatalf("group filter: %v", ids)
	}
	for i, id := range []string{res.Group + "-1", res.Group + "-2"} {
		b, _ := os.ReadFile(filepath.Join(s.runsDir(), id+".json"))
		var r Run
		json.Unmarshal(b, &r)
		if r.Status != "done" || r.Group == nil || !r.Group.Parallel || r.Group.Name != "form-grup" || r.Config.Labels["gpu"] != "H100" {
			t.Errorf("%s: %s %+v", id, r.Status, r.Group)
		}
		if strings.Contains(string(b), "KEY-") || strings.Contains(string(b), "secret-h") {
			t.Errorf("%s: secret stored", id)
		}
		if want := []string{"hedef-a", "hedef-2"}[i]; r.Name != want {
			t.Errorf("target name %q, want %q", r.Name, want)
		}
	}
}
