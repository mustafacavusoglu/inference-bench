package main

// HTTP API + embedded web UI. One benchmark at a time on purpose: parallel runs would skew each other.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var safeID = regexp.MustCompile(`^[\w.-]{1,80}$`)

type server struct {
	dir  string
	mu   sync.Mutex
	live []*Runner          // runners of the latest start: one run, or every target of a group
	stop context.CancelFunc // stops them all; nil when nothing runs
	lc   listCache          // run list items by file (server_ui.go)
}

func (s *server) runsDir() string     { return filepath.Join(s.dir, "runs") }
func (s *server) datasetsDir() string { return filepath.Join(s.dir, "datasets") }

func saveRun(path string) func(*Run) { return saveRunTo(path, nil) }

// notRegular: path exists and is not a plain file (a device, a pipe, a directory).
func notRegular(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.Mode().IsRegular()
}

// saveRunTo writes the run atomically (a device or a pipe is written directly). A failure is logged and shown as a run warning;
// last (optional) holds the result of the latest save.
func saveRunTo(path string, last *error) func(*Run) {
	return func(r *Run) {
		var err error
		if notRegular(path) { // -o /dev/null as root: a rename would replace the device with a file
			err = os.WriteFile(path, r.JSON(), 0o644)
		} else {
			tmp := path + ".tmp"
			if err = os.WriteFile(tmp, r.JSON(), 0o644); err == nil {
				if err = os.Rename(tmp, path); err != nil {
					os.Remove(tmp)
				}
			}
		}
		if last != nil {
			*last = err
		}
		if err != nil {
			log.Printf("run dosyası kaydedilemedi (%s): %v", path, err)
			w := "Sonuç dosyası kaydedilemedi, sonuçlar kalıcı olmayabilir: " + err.Error()
			r.update(func() {
				if !slices.Contains(r.Warnings, w) {
					r.Warnings = append(r.Warnings, w)
				}
			})
		}
	}
}

func newServer(dir string) (*server, error) {
	s := &server{dir: dir}
	for _, d := range []string{s.runsDir(), s.datasetsDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	// runs left "running" by a crashed/restarted pod
	files, _ := filepath.Glob(filepath.Join(s.runsDir(), "*.json"))
	for _, f := range files {
		if r, err := readRun(f); err == nil && (r.Status == "running" || r.Status == "queued") {
			r.Status, r.Error = "failed", ptr("Pod yeniden başladı, test yarıda kaldı")
			saveRun(f)(r)
		}
	}
	return s, nil
}

func readRun(path string) (*Run, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r := &Run{}
	err = json.Unmarshal(b, r)
	scrubURLs(r)
	return r, err
}

// active returns the live runner with this id (nil if none) and whether its start is still in progress.
func (s *server) active(id string) (*Runner, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rn := range s.live {
		if rn.run.ID == id {
			return rn, s.stop != nil
		}
	}
	return nil, false
}

func (s *server) load(id string) (*Run, error) {
	if cur, _ := s.active(id); cur != nil {
		return cur.run, nil
	}
	if !safeID.MatchString(id) {
		return nil, errNotFound
	}
	r, err := readRun(filepath.Join(s.runsDir(), id+".json"))
	if err != nil {
		return nil, errNotFound
	}
	return r, nil
}

var errNotFound = errors.New("test bulunamadı")

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"detail": msg})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if b, ok := v.([]byte); ok {
		w.Write(b)
		return
	}
	json.NewEncoder(w).Encode(v)
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]bool{"ok": true}) })
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(mustRead("web/index.html"))
	})
	mux.HandleFunc("GET /static/plotly.min.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "max-age=86400")
		w.Write(mustRead("web/plotly.min.js"))
	})
	mux.HandleFunc("POST /api/resolve", s.resolve)
	mux.HandleFunc("POST /api/runs", s.start)
	mux.HandleFunc("GET /api/runs", s.list)
	mux.HandleFunc("GET /api/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		run, err := s.load(r.PathValue("id"))
		if err != nil {
			fail(w, 404, err.Error())
			return
		}
		reply(w, run.JSON())
	})
	mux.HandleFunc("POST /api/runs/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		cur, busy := s.active(r.PathValue("id"))
		if cur == nil || !busy || !slices.Contains([]string{"running", "queued"}, cur.run.status()) {
			fail(w, 409, "Bu test çalışmıyor")
			return
		}
		if !mayChange(r, cur.run) {
			fail(w, 403, "Bu testi yalnız sahibi ("+cur.run.Owner+") durdurabilir")
			return
		}
		s.mu.Lock()
		if s.stop != nil && slices.Contains(s.live, cur) { // still the start that was checked, not a newer one
			s.stop() // a group stops as a whole
		}
		s.mu.Unlock()
		reply(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("DELETE /api/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if cur, busy := s.active(id); cur != nil && busy {
			fail(w, 409, "Çalışan test (veya çalışan grubun testi) silinemez, önce durdurun")
			return
		}
		run, err := s.load(id)
		if err != nil {
			fail(w, 404, err.Error())
			return
		}
		if !mayChange(r, run) {
			fail(w, 403, "Bu testi yalnız sahibi ("+run.Owner+") silebilir")
			return
		}
		os.Remove(filepath.Join(s.runsDir(), id+".json"))
		reply(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/runs/{id}/report", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("download") != "" && safeID.MatchString(r.PathValue("id")) {
			w.Header().Set("Content-Disposition", `attachment; filename="`+r.PathValue("id")+`-rapor.html"`)
		}
		s.report(w, []string{r.PathValue("id")})
	})
	mux.HandleFunc("GET /api/runs/{id}/download", s.download)
	mux.HandleFunc("POST /api/runs/import", s.importRun)
	mux.HandleFunc("GET /api/metrics", s.metrics)
	mux.HandleFunc("POST /api/report", s.customReport)
	mux.HandleFunc("GET /api/compare", func(w http.ResponseWriter, r *http.Request) {
		ids := slices.DeleteFunc(strings.Split(r.URL.Query().Get("ids"), ","), func(id string) bool { return id == "" })
		if len(ids) == 0 {
			fail(w, 400, "ids gerekli: /api/compare?ids=a,b")
			return
		}
		s.report(w, ids[:min(len(ids), 8)])
	})
	mux.HandleFunc("GET /api/groups/{gid}/compare/{i}", s.groupCompare)
	mux.HandleFunc("GET /api/datasets", s.datasets)
	mux.HandleFunc("GET /api/discover", s.discover)
	mux.HandleFunc("GET /metrics", s.promMetrics) // behind IBENCH_TOKEN when it is set (requireToken)
	mux.HandleFunc("POST /api/datasets", s.upload)
	return knownHost(sameOrigin(requireToken(mux, os.Getenv("IBENCH_TOKEN"))))
}

// knownHost stops DNS rebinding when nothing else authenticates the caller: a web page whose own name is made to
// resolve to this machine is "same origin" for the browser, so sameOrigin cannot see it, but it still sends its own
// name as Host. Allowed: IP addresses, localhost, names without a dot (a public site cannot have one) and
// IBENCH_HOSTS. With IBENCH_TOKEN or oauth-proxy the page has no valid cookie, so any Host is fine.
func knownHost(next http.Handler) http.Handler {
	if os.Getenv("IBENCH_TOKEN") != "" || os.Getenv("IBENCH_BEHIND_PROXY") != "" {
		return next
	}
	allowed := envList("IBENCH_HOSTS")
	for i, a := range allowed {
		allowed[i] = hostName(a)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := hostName(r.Host)
		known := !strings.Contains(host, ".") || strings.HasSuffix(host, ".localhost") || net.ParseIP(host) != nil ||
			slices.Contains(allowed, host)
		if !known && r.URL.Path != "/healthz" {
			fail(w, 403, fmt.Sprintf("%q adıyla erişim kapalı: bu adı IBENCH_HOSTS ortam değişkenine ekleyin ya da IBENCH_TOKEN ayarlayın", host))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hostName is a Host header or an IBENCH_HOSTS entry without port, brackets and final dot, in lower case.
func hostName(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
}

// sameOrigin refuses state-changing browser requests from another origin. SameSite cookies do not stop
// this on OpenShift: every Route under *.apps.<cluster> is the same site. API clients (curl) send
// neither Sec-Fetch-Site nor Origin and are not affected.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			site, origin := r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Origin")
			cross := site != "" && site != "same-origin" && site != "none"
			if site == "" && origin != "" {
				u, err := url.Parse(origin)
				cross = err != nil || (u.Host != r.Host && u.Host != r.Header.Get("X-Forwarded-Host"))
			}
			if cross {
				fail(w, 403, "başka bir siteden gelen istek reddedildi")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) resolve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Endpoint Endpoint `json:"endpoint"`
	}
	req.Endpoint = Endpoint{Port: 8080, Scheme: "http", VerifyTLS: true}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		fail(w, 400, "geçersiz JSON")
		return
	}
	if err := validateHeaders(req.Endpoint.Headers); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if ep := req.Endpoint; (ep.Scheme != "http" && ep.Scheme != "https") || ep.Port < 1 || ep.Port > 65535 {
		fail(w, 400, "endpoint.scheme http | https, endpoint.port 1-65535 olmalı")
		return
	}
	if err := checkNamespace(req.Endpoint); err != nil {
		fail(w, 403, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := probe(ctx, req.Endpoint)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	reply(w, res)
}

func (s *server) start(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	mc, multi, err := parseMulti(body)
	if err == nil {
		err = refuseComparisonFiles(mc.Comparisons)
	}
	if err == nil && !multi {
		var cfg Config
		cfg, err = parseConfig(body)
		mc.Targets = []Config{cfg}
	}
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	for _, cfg := range mc.Targets {
		if err := checkNamespace(cfg.Endpoint); err != nil {
			fail(w, 403, err.Error())
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		name := s.live[0].run.Name
		if g := s.live[0].run.Group; g != nil {
			name = cmp.Or(g.Name, g.ID) + " (grup)"
		}
		fail(w, 409, "Zaten çalışan bir test var: "+name)
		return
	}
	gid := newRunID()
	mk := func(i int, cfg Config) *Runner {
		id := gid
		if multi {
			id = fmt.Sprintf("%s-%d", gid, i+1) // group members sort together in the history
		}
		rn := NewRunner(id, cfg, s.dir, saveRun(filepath.Join(s.runsDir(), id+".json")))
		rn.run.Owner = user(r)
		return rn
	}
	if multi {
		s.live = groupRunners(mc, gid, mk)
	} else {
		s.live = []*Runner{mk(0, mc.Targets[0])}
	}
	for _, rn := range s.live {
		rn.save(rn.run)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	go func(rns []*Runner) {
		runGroup(ctx, rns, mc.Parallel)
		s.mu.Lock()
		s.stop = nil
		s.mu.Unlock()
		cancel()
	}(s.live)
	res := map[string]string{"id": s.live[0].run.ID}
	if multi {
		res["group"] = gid
	}
	reply(w, res)
}

func newRunID() string {
	b := make([]byte, 2)
	rand.Read(b)
	return time.Now().Format("20060102-150405-") + hex.EncodeToString(b)
}

func (s *server) report(w http.ResponseWriter, ids []string) {
	var runs [][]byte
	for _, id := range ids {
		if id == "" {
			continue
		}
		run, err := s.load(id)
		if err != nil {
			fail(w, 404, err.Error())
			return
		}
		runs = append(runs, run.JSON())
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(renderReport(runs))
}

func (s *server) datasets(w http.ResponseWriter, _ *http.Request) {
	type ds struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	files, _ := filepath.Glob(filepath.Join(s.datasetsDir(), "*.jsonl"))
	out := []ds{}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		out = append(out, ds{filepath.Base(f), bytes.Count(bytes.TrimSpace(b), []byte("\n")) + 1})
	}
	reply(w, out)
}

var unsafeChars = regexp.MustCompile(`[^\w.-]`)

func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	const limit = 50 << 20
	r.Body = http.MaxBytesReader(w, r.Body, limit+1<<20)
	file, hdr, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "dosya okunamadı (en fazla 50 MB)")
		return
	}
	defer file.Close()
	name := unsafeChars.ReplaceAllString(strings.TrimSuffix(filepath.Base(hdr.Filename), filepath.Ext(hdr.Filename)), "_")
	if name == "" {
		name = "data"
	}
	name = name[:min(len(name), 60)] + ".jsonl"
	var buf bytes.Buffer
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 1<<20), limit)
	n := 0
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		n++
		var row struct {
			Prompt   *string `json:"prompt"`
			Messages []any   `json:"messages"`
		}
		if json.Unmarshal(line, &row) != nil || (row.Prompt == nil && len(row.Messages) == 0) {
			fail(w, 400, "Satır "+itoa(n)+": 'prompt' (metin) veya 'messages' (liste) alanı olan JSON olmalı")
			return
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if sc.Err() != nil || n == 0 {
		fail(w, 400, "Dosya boş veya okunamadı")
		return
	}
	if err := os.WriteFile(filepath.Join(s.datasetsDir(), name), buf.Bytes(), 0o644); err != nil {
		fail(w, 500, err.Error())
		return
	}
	reply(w, map[string]any{"name": name, "count": n})
}

// ---------------------------------------------------------------- access control

func envList(k string) []string {
	var out []string
	for _, v := range strings.Split(os.Getenv(k), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// checkNamespace limits name-based endpoints (service/route/pod) to IBENCH_NAMESPACES. Empty = any namespace.
func checkNamespace(ep Endpoint) error {
	allowed := envList("IBENCH_NAMESPACES")
	if len(allowed) == 0 || !ep.byName() || slices.Contains(allowed, ep.Namespace) {
		return nil
	}
	return fmt.Errorf("namespace %q izinli değil (izinli: %s)", ep.Namespace, strings.Join(allowed, ", "))
}

// user is the login that oauth-proxy sends in X-Forwarded-User. It is read only with IBENCH_BEHIND_PROXY set:
// without the proxy in front, any client can send that header.
func user(r *http.Request) string {
	if os.Getenv("IBENCH_BEHIND_PROXY") == "" {
		return ""
	}
	return r.Header.Get("X-Forwarded-User")
}

// mayChange: a run without owner is anyone's; else only its owner or a user in IBENCH_ADMINS.
func mayChange(r *http.Request, run *Run) bool {
	u := user(r)
	return run.Owner == "" || (u != "" && (u == run.Owner || slices.Contains(envList("IBENCH_ADMINS"), u)))
}

// requireToken guards everything except the page, static files and /healthz with IBENCH_TOKEN:
// "Authorization: Bearer <token>", or the cookie that "/?token=<token>" sets for the browser.
func requireToken(next http.Handler, token string) http.Handler {
	if token == "" {
		return next
	}
	hash := func(s string) []byte { h := sha256.Sum256([]byte(s)); return []byte(hex.EncodeToString(h[:])) }
	want := hash(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if t := r.URL.Query().Get("token"); p == "/" && t != "" {
			if subtle.ConstantTimeCompare(hash(t), want) == 1 {
				http.SetCookie(w, &http.Cookie{Name: "ibench_token", Value: string(want), Path: "/", MaxAge: 30 * 86400,
					HttpOnly: true, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", SameSite: http.SameSiteStrictMode})
			}
			http.Redirect(w, r, "/", http.StatusSeeOther) // drop the token from the address bar
			return
		}
		if p != "/" && p != "/healthz" && !strings.HasPrefix(p, "/static/") {
			bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			c, _ := r.Cookie("ibench_token")
			if subtle.ConstantTimeCompare(hash(bearer), want) != 1 && (c == nil || subtle.ConstantTimeCompare([]byte(c.Value), want) != 1) {
				fail(w, 401, "Yetkisiz: IBENCH_TOKEN gerekli")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// exposedWithoutAuth: serve listens beyond loopback with neither IBENCH_TOKEN nor oauth-proxy in front.
func exposedWithoutAuth(addr string) bool {
	if os.Getenv("IBENCH_TOKEN") != "" || os.Getenv("IBENCH_BEHIND_PROXY") != "" {
		return false
	}
	host, _, _ := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return host != "localhost" && (ip == nil || !ip.IsLoopback())
}
