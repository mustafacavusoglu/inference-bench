package main

// HTTP handlers behind the web UI's history list, downloads, run import and report builder.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------- run list (search, paging, cache)

type listItem struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	Created     string            `json:"created"`
	Owner       string            `json:"owner,omitempty"`
	Group       *RunGroup         `json:"group,omitempty"`
	Model       string            `json:"model"`
	StagesDone  int               `json:"stages_done"`
	StagesTotal int               `json:"stages_total"`
	PeakOut     *float64          `json:"peak_out_tok_per_s"`
	BestTTFT    *float64          `json:"best_ttft_p50_ms"`
	Labels      map[string]string `json:"labels,omitempty"`
}

func itemOf(id string, r *Run) listItem {
	it := listItem{ID: id, Name: r.Name, Status: r.Status, Created: r.Created, Owner: r.Owner, Group: r.Group, Model: r.Config.Model,
		StagesDone: len(r.Stages), StagesTotal: stagesTotal(r.Config.Load), Labels: r.Config.Labels}
	if r.Resolved != nil {
		it.Model = r.Resolved.Model
	}
	for _, st := range r.Stages {
		if st.TTFT == nil {
			continue
		}
		if it.PeakOut == nil || st.OutTokPerS > *it.PeakOut {
			it.PeakOut = ptr(st.OutTokPerS)
		}
		if it.BestTTFT == nil || st.TTFT.P50 < *it.BestTTFT {
			it.BestTTFT = ptr(st.TTFT.P50)
		}
	}
	return it
}

// listCache keeps the list item of every finished run file, keyed by file name and checked against
// mtime + size, so the 10 s poll of the page does not read and parse every run file again.
type listCache struct {
	mu sync.Mutex
	m  map[string]cachedItem
}

type cachedItem struct {
	mod  time.Time
	size int64
	it   listItem
}

// listItems returns all runs, newest file name first. A run of the latest start (possibly still running)
// is read from memory and never cached; every other run comes from its file.
func (s *server) listItems() []listItem {
	files, _ := filepath.Glob(filepath.Join(s.runsDir(), "*.json"))
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	s.lc.mu.Lock()
	defer s.lc.mu.Unlock()
	next := make(map[string]cachedItem, len(files))
	out := make([]listItem, 0, len(files))
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".json")
		if cur, _ := s.active(id); cur != nil {
			var r Run
			json.Unmarshal(cur.run.JSON(), &r) // consistent snapshot of a possibly-running run
			out = append(out, itemOf(id, &r))
			continue
		}
		fi, err := os.Stat(f)
		if err != nil {
			continue
		}
		c, ok := s.lc.m[f]
		if !ok || !c.mod.Equal(fi.ModTime()) || c.size != fi.Size() {
			r, err := readRun(f)
			if err != nil {
				continue
			}
			c = cachedItem{fi.ModTime(), fi.Size(), itemOf(id, r)}
		}
		next[f] = c
		out = append(out, c.it)
	}
	s.lc.m = next
	return out
}

func (it listItem) matches(q string) bool {
	hay := []string{it.ID, it.Name, it.Model, it.Owner}
	if it.Group != nil {
		hay = append(hay, it.Group.Name)
	}
	for k, v := range it.Labels {
		hay = append(hay, k+"="+v)
	}
	return slices.ContainsFunc(hay, func(h string) bool { return strings.Contains(strings.ToLower(h), q) })
}

// list: GET /api/runs. Optional query: q (search in id, name, model, label, owner, group name),
// group (group id), limit + offset (paging). The answer is always a JSON array; X-Total-Count is the
// number of matches before paging. Without limit, every match is returned.
func (s *server) list(w http.ResponseWriter, r *http.Request) {
	q, gid := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q"))), r.URL.Query().Get("group")
	items := slices.DeleteFunc(s.listItems(), func(it listItem) bool {
		return (q != "" && !it.matches(q)) || (gid != "" && (it.Group == nil || it.Group.ID != gid))
	})
	w.Header().Set("X-Total-Count", strconv.Itoa(len(items)))
	if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 {
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		off = min(max(off, 0), len(items))
		items = items[off:min(off+limit, len(items))]
	}
	reply(w, items)
}

// ---------------------------------------------------------------- downloads, import

// download: GET /api/runs/{id}/download sends the run JSON as a file.
func (s *server) download(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.load(id)
	if err != nil || !safeID.MatchString(id) {
		fail(w, 404, errNotFound.Error())
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.json"`)
	reply(w, run.JSON())
}

const importLimit = 20 << 20

var importSlot = make(chan struct{}, 1) // one import at a time: decoding a big run file takes a lot of memory

// sanitizeImported applies the limits a run made by ibench itself always meets, so an uploaded file cannot
// bloat the history list, /metrics or the page (name, labels, warnings, stages, samples).
func sanitizeImported(run *Run) error {
	if utf8.RuneCountInString(run.Name) > 100 {
		return errors.New("run: name en fazla 100 karakter")
	}
	if err := validateLabels(run.Config.Labels); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if len(run.Stages) > 64 {
		return fmt.Errorf("run: en fazla 64 aşama (%d verildi)", len(run.Stages))
	}
	if run.Finished != nil {
		if _, err := time.Parse(time.RFC3339, *run.Finished); err != nil {
			run.Finished = nil
		}
	}
	if len(run.Warnings) > 50 {
		run.Warnings = run.Warnings[:50]
	}
	for i, w := range run.Warnings {
		if len(w) > 500 {
			run.Warnings[i] = w[:500]
		}
	}
	for i := range run.Stages {
		if s := &run.Stages[i]; len(s.Samples) > 5000 {
			s.Samples = s.Samples[:5000]
		}
	}
	return nil
}

// importRun: POST /api/runs/import takes a run JSON written by the CLI or a Job, as a multipart "file" or as the
// raw body. It is decoded through the typed Run (markup in a number is refused), gets a new id and the uploader
// as owner, and is stored like any other run. Secrets are scrubbed again, and a group link is dropped.
func (s *server) importRun(w http.ResponseWriter, r *http.Request) {
	select {
	case importSlot <- struct{}{}:
		defer func() { <-importSlot }()
	default:
		fail(w, 429, "başka bir içe aktarma sürüyor, biraz sonra tekrar deneyin")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, importLimit+1<<20)
	var b []byte
	var err error
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		var f io.ReadCloser
		if f, _, err = r.FormFile("file"); err == nil {
			defer f.Close()
			b, err = io.ReadAll(io.LimitReader(f, importLimit+1))
		}
	} else {
		b, err = io.ReadAll(r.Body)
	}
	if err != nil || len(b) == 0 || len(b) > importLimit {
		fail(w, 400, "dosya okunamadı (en fazla 20 MB)")
		return
	}
	run, err := parseRunBytes(b, "run")
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := sanitizeImported(run); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if !slices.Contains([]string{"done", "failed", "stopped", "running", "queued"}, run.Status) {
		fail(w, 400, fmt.Sprintf("run: status geçersiz: %q", run.Status))
		return
	}
	id := newRunID()
	for i := 0; i < 5; i++ {
		if _, err := os.Stat(filepath.Join(s.runsDir(), id+".json")); err != nil {
			break
		}
		id = newRunID()
	}
	run.ID, run.Owner, run.Group = id, user(r), nil
	run.Config.Endpoint.APIKey = ""
	run.Config.Endpoint.Headers = redactHeaders(run.Config.Endpoint.Headers)
	if run.Name == "" {
		run.Name = id
	}
	if _, err := time.Parse(time.RFC3339, run.Created); err != nil {
		run.Created = nowISO()
	}
	if run.Warnings == nil {
		run.Warnings = []string{}
	}
	if run.Status == "running" || run.Status == "queued" { // the CLI stopped before it could write the end
		run.Status = "stopped"
		run.Warnings = append(run.Warnings, "İçe aktarılan dosya tamamlanmamış (status: running); durduruldu olarak kaydedildi.")
	}
	if run.Stages == nil {
		run.Stages = []Stage{}
	}
	if run.Timeseries == nil {
		run.Timeseries = []TSPoint{}
	}
	if run.GPUSeries == nil {
		run.GPUSeries = []GPUPoint{}
	}
	var saveErr error
	saveRunTo(filepath.Join(s.runsDir(), id+".json"), &saveErr)(run)
	if saveErr != nil {
		fail(w, 500, saveErr.Error())
		return
	}
	reply(w, map[string]string{"id": id})
}

// ---------------------------------------------------------------- report builder

// metrics: GET /api/metrics lists the metrics a custom report may show (the same names as "ibench report -metrics").
func (s *server) metrics(w http.ResponseWriter, _ *http.Request) {
	out := make([]metricDef, 0, len(reportMetrics))
	for _, m := range reportMetrics {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	reply(w, out)
}

// apiRun is a run of the report builder: "id" or {"id": "...", "name": "label in the report"}.
type apiRun struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (r *apiRun) UnmarshalJSON(b []byte) error {
	if json.Unmarshal(b, &r.ID) == nil {
		return nil
	}
	type plain apiRun
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode((*plain)(r))
}

// customReport: POST /api/report has the shape of report.json with run ids instead of file names:
// {"title": "...", "runs": ["id", {"id": "...", "name": "..."}], "metrics": ["ttft.p95", ...]}.
// The answer is the report HTML (400 for an invalid spec, 404 for an unknown run).
func (s *server) customReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title   string   `json:"title"`
		Runs    []apiRun `json:"runs"`
		Metrics []string `json:"metrics"`
	}
	d := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		fail(w, 400, "geçersiz JSON: "+err.Error())
		return
	}
	sp := reportSpec{Title: req.Title, Metrics: req.Metrics}
	for _, ar := range req.Runs {
		sp.Runs = append(sp.Runs, specRun{File: ar.ID, Name: ar.Name})
	}
	runs, view, err := buildReportView(sp, "rapor", func(id string) ([]byte, error) {
		run, err := s.load(id)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		return run.JSON(), nil
	})
	if err != nil {
		code := 400
		if errors.Is(err, errNotFound) {
			code = 404
		}
		fail(w, code, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(renderReportView(runs, view))
}

// stagesTotal: the planned number of stages (a search runs at most max_steps, plus one confirm stage).
func stagesTotal(l LoadCfg) int {
	if l.Search == nil {
		return len(l.Levels)
	}
	if l.Search.Confirm {
		return l.Search.MaxSteps + 1
	}
	return l.Search.MaxSteps
}
