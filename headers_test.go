package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Custom headers reach every endpoint request, Host overrides the request host, and values never reach the run file.
func TestCustomHeaders(t *testing.T) {
	mock := newMock("mock-model", 1).handler()
	var seen, missing atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tenant") != "team-a" || r.Header.Get("Authorization") != "Custom s3cret" || r.Host != "llm.internal" {
			missing.Add(1)
			http.Error(w, "missing header", 401)
			return
		}
		seen.Add(1)
		mock.ServeHTTP(w, r)
	}))
	defer srv.Close()
	t.Setenv("IBENCH_TEST_TOKEN", "s3cret")
	r := runAgainstWith(t, srv.URL, `{"endpoint":{"type":"url","url":"%s","api_key":"ignored",
		"headers":{"X-Tenant":"team-a","Authorization":"Custom ${IBENCH_TEST_TOKEN}","Host":"llm.internal"}},
		"dataset":{"input_tokens":50,"output_tokens":8},"load":{"levels":[2],"requests_per_stage":6,"warmup":1},
		"prometheus":{"enabled":false},"local_gpu":false}`)
	if missing.Load() != 0 || seen.Load() == 0 || r.Stages[0].OK != 8 { // max(requests_per_stage, 4×level)
		t.Fatalf("seen %d, missing %d, ok %d", seen.Load(), missing.Load(), r.Stages[0].OK)
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "team-a") || !strings.Contains(string(b), `"X-Tenant":"***"`) {
		t.Fatalf("header values must be redacted: %s", b)
	}
}

func TestHeaderValidation(t *testing.T) {
	for _, h := range []string{`{"Bad Name":"x"}`, `{"Content-Length":"1"}`, `{"X-A":"a\nb"}`} {
		if _, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://x","headers":` + h + `}}`)); err == nil {
			t.Error("must reject", h)
		}
	}
	h := map[string]string{"X-A": "${IBENCH_SURELY_UNSET_VAR}"}
	if err := expandHeaderEnv(h); err == nil {
		t.Error("unset env var must be an error")
	}
}

// runAgainstWith is runAgainst plus the ${VAR} expansion that "ibench run" does.
func runAgainstWith(t *testing.T, url, cfgJSON string) *Run {
	t.Helper()
	cfg, err := parseConfig([]byte(strings.Replace(cfgJSON, "%s", url, 1)))
	if err == nil {
		err = expandHeaderEnv(cfg.Endpoint.Headers)
	}
	if err != nil {
		t.Fatal(err)
	}
	rn := NewRunner("t", cfg, t.TempDir(), func(*Run) {})
	rn.Run(context.Background())
	if rn.run.Status != "done" {
		t.Fatalf("status %s: %v", rn.run.Status, *rn.run.Error)
	}
	return rn.run
}
