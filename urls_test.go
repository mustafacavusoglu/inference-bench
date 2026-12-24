package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStoredURLs(t *testing.T) {
	for _, u := range []string{"http://bob:pw@h:8000", " http://bob:pw@h:8000", "http://bob:pa^ss%zz@h", "bob:pw@h:8000", "http://h/v1?token=pw", "h:8000"} {
		for _, cfg := range []string{
			`{"endpoint":{"type":"url","url":%s}}`,
			`{"endpoint":{"type":"url","url":"http://h","metrics_url":%s}}`,
			`{"endpoint":{"type":"url","url":"http://h"},"prometheus":{"url":%s}}`,
		} {
			q, _ := json.Marshal(u)
			_, err := parseConfig([]byte(strings.Replace(cfg, "%s", string(q), 1)))
			if err == nil {
				t.Errorf("must refuse %q in %s", u, cfg)
			} else if strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "pa^ss") {
				t.Errorf("the error repeats the secret: %v", err)
			}
		}
	}
	c, err := parseConfig([]byte(`{"endpoint":{"type":"service","name":"m","namespace":"n","url":"localhost:8000"}}`))
	if err != nil || c.Endpoint.URL != "" {
		t.Error("a service is found by name, its leftover url is dropped:", err, c.Endpoint.URL)
	}
	ok := `{"endpoint":{"type":"url","url":" https://h/v1/ ","metrics_url":"http://10.0.0.1:8000/metrics"},"prometheus":{"url":"https://prom.example:9091"}}`
	if _, err := parseConfig([]byte(ok)); err != nil {
		t.Error(err)
	}
}

// A run file of an older version, or an uploaded one, was not checked: its secrets must not come back out.
func TestStoredSecretsAreScrubbed(t *testing.T) {
	s, _ := newServer(t.TempDir())
	file := `{"id":"old1","name":"old","status":"done","created":"2026-01-01T00:00:00Z","stages":[],"resolved":{"base_url":"http://bob:pw@h","metrics_url":"http://bob:pw@h/metrics"},"config":{"endpoint":{"type":"url","url":"http://h:8000",
		"metrics_url":"http://bob:pw@h/metrics"},"prometheus":{"enabled":true,"url":"https://bob:pw@prom.example/x?token=pw"}}}`
	old := filepath.Join(s.runsDir(), "old1.json")
	if err := os.WriteFile(old, []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	w := do(s, "POST", "/api/runs/import", file, nil)
	var imp struct{ ID string }
	json.Unmarshal(w.Body.Bytes(), &imp)
	if w.Code != 200 || imp.ID == "" {
		t.Fatal(w.Code, w.Body)
	}
	for _, id := range []string{"old1", imp.ID} {
		for _, p := range []string{"", "/download", "/report"} {
			w := do(s, "GET", "/api/runs/"+id+p, "", nil)
			if b := w.Body.String(); w.Code != 200 || strings.Contains(b, "bob") || strings.Contains(b, "token=pw") || !strings.Contains(b, "https://prom.example/x") {
				t.Errorf("%s%s: %d, secret or missing address", id, p, w.Code)
			}
		}
	}
	if b, err := loadRunFile(old); err != nil || strings.Contains(string(b), "bob") { // ibench report old1.json
		t.Error("loadRunFile", err)
	}
}

func TestOrigin(t *testing.T) {
	same := [][2]string{{"http://h", "http://H:80/metrics"}, {"https://h/base", "https://h:443/metrics"}, {"http://[::1]:8000", "http://[::1]:8000/metrics"}}
	for _, p := range same {
		if origin(p[0]) != origin(p[1]) || origin(p[0]) == "" {
			t.Errorf("%v must be the same server", p)
		}
	}
	a := reqAuth{key: "k"}
	for _, m := range []string{"http://h:8001/metrics", "https://h:8000/metrics", "http://h.evil:8000/metrics", "http://h:8000@evil/metrics", "", "http://h:8000%zz"} {
		if metricsAuth("http://h:8000", m, a).key != "" {
			t.Errorf("%s must not get the key", m)
		}
	}
	if metricsAuth("", "", a).key != "" {
		t.Error("two unreadable addresses are not the same server")
	}
}

// The endpoint's key and headers must not reach a metrics_url on another server, on any of the paths that read it:
// the run (scrape, telemetry, provenance) and "Bağlantıyı test et".
func TestMetricsURLGetsNoForeignKey(t *testing.T) {
	mock := newMock("mock-model", 1).handler()
	var leaked, scraped, authed atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scraped.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
			leaked.Add(1)
		}
		mock.ServeHTTP(w, r)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" || r.Header.Get("X-Api-Key") != "s3cret" {
			http.Error(w, "no key", 401)
			return
		}
		if r.URL.Path == "/metrics" {
			authed.Add(1)
		}
		mock.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ep := `{"type":"url","url":"%s","api_key":"s3cret","headers":{"X-Api-Key":"s3cret"}`
	rest := `,"dataset":{"input_tokens":50,"output_tokens":8},"load":{"levels":[2],"requests_per_stage":6,"warmup":1},"prometheus":{"enabled":false},"local_gpu":false}`

	r := runAgainstWith(t, srv.URL, `{"endpoint":`+ep+`,"metrics_url":"`+other.URL+`/metrics"}`+rest)
	if r.Resolved.MetricsURL == nil || r.Stages[0].Server == nil {
		t.Error("the metrics are still read, without the key:", r.Warnings)
	}
	// a metrics_url on another server that wants the key: the warning must say why it was not sent
	strict := httptest.NewServer(http.NotFoundHandler())
	defer strict.Close()
	for cfg, want := range map[string]bool{ep + `,"metrics_url":"` + strict.URL + `/metrics"}`: true, ep + `,"metrics_url":"` + srv.URL + `/yok"}`: false} {
		w := strings.Join(runAgainstWith(t, srv.URL, `{"endpoint":`+strings.ReplaceAll(cfg, "%s", srv.URL)+rest).Warnings, "\n")
		if !strings.Contains(w, "/metrics okunamadı") || strings.Contains(w, "oraya gönderilmedi") != want {
			t.Errorf("warning (key withheld: %v): %s", want, w)
		}
	}
	s, _ := newServer(t.TempDir())
	w := do(s, "POST", "/api/resolve", `{"endpoint":`+strings.Replace(ep, "%s", srv.URL, 1)+`,"metrics_url":"`+other.URL+`/metrics"}}`, nil)
	if !strings.Contains(w.Body.String(), `"metrics_ok":true`) {
		t.Error("resolve:", w.Body)
	}
	if leaked.Load() != 0 || scraped.Load() < 4 {
		t.Errorf("%d of %d requests carried the key to another server", leaked.Load(), scraped.Load())
	}
	if r := runAgainstWith(t, srv.URL, `{"endpoint":`+ep+`}`+rest); r.Resolved.MetricsURL == nil || authed.Load() == 0 {
		t.Error("<endpoint>/metrics still needs the key:", r.Warnings)
	}
}

// DNS rebinding: the page's own name resolves to this machine, so Origin and Host agree and sameOrigin lets it pass.
func TestKnownHost(t *testing.T) {
	s, _ := newServer(t.TempDir())
	code := func(method, host, path string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"endpoint":{"type":"url","url":"http://127.0.0.1:1"}}`))
		r.Host = host
		r.Header.Set("Origin", "http://"+host)
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		return w.Code
	}
	for _, h := range []string{"evil.example", "evil.example:8080", "EVIL.example.:8080", "127.0.0.1.evil.example:8080"} {
		if a, b := code("GET", h, "/api/runs"), code("POST", h, "/api/resolve"); a != 403 || b != 403 {
			t.Errorf("%s: GET %d, POST %d", h, a, b)
		}
		if c := code("GET", h, "/healthz"); c != 200 {
			t.Errorf("%s: /healthz %d", h, c)
		}
	}
	for _, h := range []string{"localhost:8080", "127.0.0.1:8080", "[::1]:8080", "[::1]", "192.168.1.20:8080", "my-laptop:8080", "ibench"} {
		if c := code("GET", h, "/api/runs"); c != 200 {
			t.Errorf("%s: %d", h, c)
		}
	}
	for _, env := range [][2]string{{"IBENCH_HOSTS", "a.example, Evil.example"}, {"IBENCH_HOSTS", "evil.example:8080"}, {"IBENCH_BEHIND_PROXY", "1"}} {
		t.Setenv(env[0], env[1])
		if c := code("GET", "evil.example:8080", "/api/runs"); c != 200 {
			t.Errorf("%s=%s: %d", env[0], env[1], c)
		}
		t.Setenv(env[0], "")
	}
	t.Setenv("IBENCH_TOKEN", "s3cret")
	if c := code("GET", "evil.example:8080", "/api/runs"); c != 401 {
		t.Errorf("with IBENCH_TOKEN the token decides: %d", c)
	}
}
