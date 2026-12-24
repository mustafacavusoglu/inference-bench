package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The pod's ServiceAccount token must reach only the built-in Thanos, never a user-chosen prometheus.url.
func TestPromTokenNotSentToCustomURL(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("SA-SECRET"), 0o600)
	old := saDir
	saDir = dir
	defer func() { saDir = old }()

	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.Write([]byte(`{"data":{"result":[{"value":[1,"2"]}]}}`))
	}))
	defer srv.Close()

	for _, tok := range []string{"", "EXPLICIT"} {
		cfg, _ := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://x"},"prometheus":{"url":"` + srv.URL + `"}}`))
		cfg.Prometheus.Token = tok
		rn := NewRunner("t", cfg, dir, func(*Run) {})
		rn.run.Resolved = &Resolved{}
		if reason := rn.setupPrometheus(context.Background()); reason != "" {
			t.Fatal(reason)
		}
		want := ""
		if tok != "" {
			want = "Bearer " + tok
		}
		if got != want {
			t.Errorf("token %q: Authorization = %q, want %q", tok, got, want)
		}
		if b := string(rn.run.JSON()); strings.Contains(b, "SA-SECRET") || strings.Contains(b, "EXPLICIT") {
			t.Error("token in run JSON")
		}
	}
}

func TestMetadataAddressBlocked(t *testing.T) {
	_, err := newClient(Endpoint{VerifyTLS: true}, 1, 2*time.Second).Get("http://169.254.169.254/latest/meta-data/")
	if err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Errorf("client: %v", err)
	}
	// called directly: on a machine without IPv6 the socket fails before the check runs
	for _, a := range []string{"169.254.169.254:80", "[fd00:ec2::254]:80", "[fe80::1]:80", "[64:ff9b::a9fe:a9fe]:80"} {
		if denyMetadata("tcp", a, nil) == nil {
			t.Errorf("%s must be refused", a)
		}
	}
	s, _ := newServer(t.TempDir())
	w := do(s, "POST", "/api/resolve", `{"endpoint":{"type":"url","url":"http://169.254.169.254"}}`, nil)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "metadata") {
		t.Errorf("resolve: %d %s", w.Code, w.Body)
	}
	if denyMetadata("tcp", "127.0.0.1:8000", nil) != nil {
		t.Error("loopback must stay allowed")
	}
}

func TestNamespaceAllowList(t *testing.T) {
	t.Setenv("IBENCH_NAMESPACES", "models-a, models-b")
	s, _ := newServer(t.TempDir())
	w := do(s, "POST", "/api/resolve", `{"endpoint":{"type":"route","name":"m","namespace":"kube-system"}}`, nil)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "izinli değil") {
		t.Errorf("resolve: %d %s", w.Code, w.Body)
	}
	if w := do(s, "POST", "/api/runs", `{"endpoint":{"type":"pod","name":"m","namespace":"x"}}`, nil); w.Code != 403 {
		t.Errorf("start: %d %s", w.Code, w.Body)
	}
	if checkNamespace(Endpoint{Type: "service", Name: "m", Namespace: "models-b"}) != nil ||
		checkNamespace(Endpoint{Type: "url", URL: "http://127.0.0.1:1"}) != nil {
		t.Error("allowed namespace / url type must pass")
	}
	t.Setenv("IBENCH_NAMESPACES", "")
	if checkNamespace(Endpoint{Type: "route", Name: "m", Namespace: "any"}) != nil {
		t.Error("empty list must allow any namespace")
	}
}

func TestOwnerCheck(t *testing.T) {
	t.Setenv("IBENCH_BEHIND_PROXY", "1")
	t.Setenv("IBENCH_ADMINS", "root")
	s, _ := newServer(t.TempDir())
	as := func(u string) http.Header { return http.Header{"X-Forwarded-User": {u}} }

	// start records the owner (the run fails fast: nothing listens on port 1)
	w := do(s, "POST", "/api/runs", `{"endpoint":{"type":"url","url":"http://127.0.0.1:1"},"prometheus":{"enabled":false},"local_gpu":false}`, as("alice"))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	id := s.live[0].run.ID
	for i := 0; i < 100; i++ {
		if _, busy := s.active(id); !busy {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if r, _ := readRun(filepath.Join(s.runsDir(), id+".json")); r == nil || r.Owner != "alice" {
		t.Fatalf("owner not saved: %+v", r)
	}
	if w := do(s, "GET", "/api/runs", "", nil); !strings.Contains(w.Body.String(), `"owner":"alice"`) {
		t.Error("list has no owner:", w.Body)
	}
	if w := do(s, "DELETE", "/api/runs/"+id, "", as("bob")); w.Code != 403 {
		t.Errorf("bob delete: %d", w.Code)
	}
	if w := do(s, "DELETE", "/api/runs/"+id, "", nil); w.Code != 403 {
		t.Errorf("anonymous delete: %d", w.Code)
	}
	if w := do(s, "DELETE", "/api/runs/"+id, "", as("alice")); w.Code != 200 {
		t.Errorf("alice delete: %d %s", w.Code, w.Body)
	}

	// stop: a running run owned by alice; root is an admin
	rn := NewRunner("r1", Config{}, s.dir, func(*Run) {})
	rn.run.Owner, rn.cancel = "alice", func() {}
	s.live, s.stop = []*Runner{rn}, func() {}
	if w := do(s, "POST", "/api/runs/r1/stop", "", as("bob")); w.Code != 403 {
		t.Errorf("bob stop: %d", w.Code)
	}
	if w := do(s, "POST", "/api/runs/r1/stop", "", as("root")); w.Code != 200 {
		t.Errorf("admin stop: %d %s", w.Code, w.Body)
	}

	// without the proxy env the header is ignored and an ownerless run is anyone's
	t.Setenv("IBENCH_BEHIND_PROXY", "")
	rn.run.Owner = ""
	if w := do(s, "POST", "/api/runs/r1/stop", "", nil); w.Code != 200 {
		t.Errorf("ownerless stop: %d", w.Code)
	}
}

func TestIBenchToken(t *testing.T) {
	t.Setenv("IBENCH_TOKEN", "s3cret")
	s, _ := newServer(t.TempDir())
	if w := do(s, "GET", "/api/runs", "", nil); w.Code != 401 {
		t.Errorf("no token: %d", w.Code)
	}
	if w := do(s, "GET", "/api/runs", "", http.Header{"Authorization": {"Bearer wrong"}}); w.Code != 401 {
		t.Errorf("wrong token: %d", w.Code)
	}
	if w := do(s, "GET", "/api/runs", "", http.Header{"Authorization": {"Bearer s3cret"}}); w.Code != 200 {
		t.Errorf("bearer: %d", w.Code)
	}
	for _, p := range []string{"/", "/healthz"} {
		if w := do(s, "GET", p, "", nil); w.Code != 200 {
			t.Errorf("%s must stay open: %d", p, w.Code)
		}
	}
	// browser: /?token= sets a cookie that the API accepts
	w := do(s, "GET", "/?token=s3cret", "", nil)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("login: %d %v", w.Code, cookies)
	}
	if w := do(s, "GET", "/api/runs", "", http.Header{"Cookie": {cookies[0].String()}}); w.Code != 200 {
		t.Errorf("cookie: %d", w.Code)
	}
	if w := do(s, "GET", "/?token=bad", "", nil); len(w.Result().Cookies()) != 0 {
		t.Error("wrong token must not set a cookie")
	}

	if exposedWithoutAuth(":8080") {
		t.Error("IBENCH_TOKEN set: no warning")
	}
	t.Setenv("IBENCH_TOKEN", "")
	if !exposedWithoutAuth(":8080") || !exposedWithoutAuth("0.0.0.0:8080") || exposedWithoutAuth("127.0.0.1:8080") || exposedWithoutAuth("localhost:8080") {
		t.Error("exposedWithoutAuth")
	}
}

func do(s *server, method, path, body string, h http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "localhost:8080" // httptest's example.com is refused by knownHost
	for k, v := range h {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	return w
}

func TestSameOriginGuard(t *testing.T) {
	h := sameOrigin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for _, c := range []struct {
		method, site, origin string
		want                 int
	}{
		{"POST", "same-site", "", 403}, // another Route under *.apps.<cluster>
		{"POST", "cross-site", "", 403},
		{"POST", "", "http://evil.apps.example", 403}, // older browsers: Origin only
		{"POST", "same-origin", "http://ibench.apps.example", 204},
		{"POST", "", "", 204}, // curl / API clients
		{"DELETE", "", "http://ibench.apps.example", 204},
		{"GET", "cross-site", "", 204},
	} {
		r := httptest.NewRequest(c.method, "http://ibench.apps.example/api/runs", nil)
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s site=%q origin=%q: %d, want %d", c.method, c.site, c.origin, w.Code, c.want)
		}
	}
}

func TestMetadataIPForms(t *testing.T) {
	for _, s := range []string{"169.254.169.254", "::ffff:169.254.169.254", "64:ff9b::a9fe:a9fe", "fd00:ec2::254", "fe80::1"} {
		if !metadataIP(netip.MustParseAddr(s)) {
			t.Error("not blocked:", s)
		}
	}
	for _, s := range []string{"127.0.0.1", "10.0.0.5", "64:ff9b::a00:5"} {
		if metadataIP(netip.MustParseAddr(s)) {
			t.Error("blocked:", s)
		}
	}
	old := envProxy
	defer func() { envProxy = old }()
	envProxy = func(*http.Request) (*url.URL, error) { return url.Parse("http://127.0.0.1:1") }
	r := httptest.NewRequest("GET", "http://169.254.169.254/latest", nil)
	if _, err := proxyDenyMetadata(r); err == nil {
		t.Error("metadata target through a proxy must be refused")
	}
}

func TestImportedRunLimits(t *testing.T) {
	bad := []Run{
		{Name: strings.Repeat("x", 101)},
		{Config: Config{Labels: map[string]string{"": "x"}}},
		{Config: Config{Labels: map[string]string{"gpu": "H100‮"}}},
		{Stages: make([]Stage, 65)},
	}
	for i := range bad {
		if sanitizeImported(&bad[i]) == nil {
			t.Errorf("case %d must be refused", i)
		}
	}
	fin := "zzzz"
	r := Run{Finished: &fin, Warnings: make([]string, 3000), Stages: []Stage{{Samples: make([][]any, 9000)}}}
	if err := sanitizeImported(&r); err != nil || r.Finished != nil || len(r.Warnings) != 50 || len(r.Stages[0].Samples) != 5000 {
		t.Fatalf("not trimmed: %v %v %d %d", err, r.Finished, len(r.Warnings), len(r.Stages[0].Samples))
	}
}

func TestPromLabelsEmptyKey(t *testing.T) {
	out := promLabels(&exportRun{id: "a", labels: map[string]string{"": "x", "-": "y"}})
	if !strings.Contains(out, `label_="x"`) {
		t.Fatal(out)
	}
}

func TestCSVSafe(t *testing.T) {
	for in, want := range map[string]string{`=HYPERLINK("x")`: `'=HYPERLINK("x")`, "+1": "'+1", "@SUM(1)": "'@SUM(1)", "Llama 8B": "Llama 8B", "": ""} {
		if got := csvSafe(in); got != want {
			t.Errorf("csvSafe(%q) = %q", in, got)
		}
	}
	if termSafe("a\x1b[2Jb\nc") != "a[2Jbc" {
		t.Error(termSafe("a\x1b[2Jb\nc"))
	}
}

func TestURLSecretsAndParallelCap(t *testing.T) {
	for _, u := range []string{"http://bob:pw@h:8000", "http://h:8000/v1?token=x"} {
		if _, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"` + u + `"}}`)); err == nil {
			t.Error("must refuse", u)
		}
	}
	tgt := `{"endpoint":{"type":"url","url":"http://h%d"}}`
	ts := []string{}
	for i := 0; i < 2; i++ {
		ts = append(ts, strings.Replace(tgt, "%d", string(rune('a'+i)), 1))
	}
	cfg := `{"parallel":true,"load":{"levels":[4096]},"targets":[` + strings.Join(ts, ",") + `]}`
	if _, _, err := parseMulti([]byte(cfg)); err == nil {
		t.Error("2×4096 in parallel must be refused")
	}
	if _, _, err := parseMulti([]byte(strings.Replace(cfg, "4096", "2048", 1))); err != nil {
		t.Error("2×2048 in parallel is allowed:", err)
	}
}

func TestWorkloadLimits(t *testing.T) {
	base := `{"endpoint":{"type":"url","url":"http://h:8000"},%s}`
	for _, c := range []string{
		`"extra_body":{"api_key":"x"}`, `"extra_body":{"Authorization":"x"}`, `"extra_body":{"n":64}`, `"extra_body":{"max_completion_tokens":9}`,
		`"tools":[1,2]`,
		`"dataset":{"images":{"count":8,"width":2048,"height":2048}}`,
		`"api":"embeddings","dataset":{"batch_size":4096,"input_tokens":1000}`,
	} {
		if _, err := parseConfig([]byte(strings.Replace(base, "%s", c, 1))); err == nil {
			t.Error("must refuse:", c)
		}
	}
	for _, c := range []string{`"extra_body":{"skip_special_tokens":false,"seed":1}`, `"dataset":{"images":{"count":1,"width":2048,"height":2048}}`} {
		if _, err := parseConfig([]byte(strings.Replace(base, "%s", c, 1))); err != nil {
			t.Error("must accept:", c, err)
		}
	}
}

// A server that ignores max_tokens must not grow the result (ITL, history) without end.
func TestRunawayStreamStops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 10_000; i++ {
			if _, err := w.Write([]byte(`data: {"choices":[{"delta":{"content":"x "}}]}` + "\n\n")); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	cfg, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"` + srv.URL + `"},"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	rn := NewRunner("t", cfg, t.TempDir(), func(*Run) {})
	rn.client = newClient(cfg.Endpoint, 4, 10*time.Second)
	rn.root = srv.URL
	r := rn.send(context.Background(), Req{Messages: []Message{{"user", "hi"}}, MaxTokens: 10}, false, time.Time{})
	if r.OK || !strings.Contains(r.Err, "max_tokens") || len(r.ITL) > 200 {
		t.Fatalf("ok=%v err=%q itl=%d", r.OK, r.Err, len(r.ITL))
	}
}

func TestLoadRunFileSizeCap(t *testing.T) {
	if _, err := os.Stat("/dev/zero"); err != nil {
		t.Skip("no /dev/zero")
	}
	if _, err := loadRunFile("/dev/zero"); err == nil || !strings.Contains(err.Error(), "MB") {
		t.Fatal("an endless file must be refused:", err)
	}
}
