package main

// GET /metrics: Prometheus gauges of the newest finished run per (name, model), so a dashboard or an
// alert can follow the capacity of a model across scheduled benchmarks.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type exportRun struct {
	id, name, model, when string
	labels                map[string]string
	cap                   Capacity
}

// exportCache keeps the parsed summary of every run file by modification time:
// a scrape re-reads only files that changed (run files can be megabytes because of the samples).
var exportCache = struct {
	sync.Mutex
	m map[string]exportCacheEntry
}{m: map[string]exportCacheEntry{}}

type exportCacheEntry struct {
	mod  time.Time
	size int64
	run  *exportRun // nil: not a finished run
}

func loadExportRun(path string) *exportRun {
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	exportCache.Lock()
	e, ok := exportCache.m[path]
	exportCache.Unlock()
	if ok && e.mod.Equal(fi.ModTime()) && e.size == fi.Size() {
		return e.run
	}
	var er *exportRun
	if r, err := readRun(path); err == nil && r.Status == "done" {
		er = &exportRun{id: strings.TrimSuffix(filepath.Base(path), ".json"), name: r.Name, model: r.Config.Model,
			when: r.Created, labels: r.Config.Labels, cap: capacityOf(r)}
		if r.Resolved != nil && r.Resolved.Model != "" {
			er.model = r.Resolved.Model
		}
		if r.Finished != nil {
			er.when = *r.Finished
		}
		if t, err := time.Parse(time.RFC3339, er.when); err == nil {
			er.when = t.UTC().Format(time.RFC3339Nano) // comparable as a string
		} else {
			er.when = "" // a crafted "finished" cannot win the newest-run choice
		}
	}
	exportCache.Lock()
	exportCache.m[path] = exportCacheEntry{fi.ModTime(), fi.Size(), er}
	exportCache.Unlock()
	return er
}

var (
	promLabelBad  = regexp.MustCompile(`[^a-zA-Z0-9_]`)
	promValEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
)

// promLabels renders {run="..",name="..",model="..",<config labels>} with escaped values.
// A config label key becomes a valid label name; a reserved or repeated name gets the prefix label_.
func promLabels(r *exportRun) string {
	pairs := [][2]string{{"run", r.id}, {"name", r.name}, {"model", r.model}}
	seen := map[string]bool{"run": true, "name": true, "model": true}
	keys := make([]string, 0, len(r.labels))
	for k := range r.labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n := promLabelBad.ReplaceAllString(k, "_")
		if n == "" || seen[n] || strings.HasPrefix(n, "__") || (n[0] >= '0' && n[0] <= '9') {
			n = "label_" + n
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		pairs = append(pairs, [2]string{n, r.labels[k]})
	}
	var sb strings.Builder
	sb.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `%s="%s"`, p[0], promValEscape.Replace(p[1]))
	}
	sb.WriteByte('}')
	return sb.String()
}

// exportRuns: the newest finished run per (name, model), which keeps the series count bounded.
func exportRuns(dir string) []*exportRun {
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	newest := map[[2]string]*exportRun{}
	for _, f := range files {
		r := loadExportRun(f)
		if r == nil {
			continue
		}
		k := [2]string{r.name, r.model}
		if cur := newest[k]; cur == nil || r.when > cur.when || (r.when == cur.when && r.id > cur.id) {
			newest[k] = r
		}
	}
	out := make([]*exportRun, 0, len(newest))
	for _, r := range newest {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func promText(runs []*exportRun) string {
	type gauge struct {
		name, help string
		val        func(*exportRun) *float64
	}
	zero := func(p *float64) *float64 { // no SLO-compliant level: 0, so an alert on "capacity dropped" fires
		if p == nil {
			return pf(0)
		}
		return p
	}
	gauges := []gauge{
		{"ibench_slo_capacity_level", "Highest load level within the SLO (0 = none).", func(r *exportRun) *float64 { return zero(r.cap.RecLevel) }},
		{"ibench_out_tok_per_s_at_slo", "Output tokens per second at the SLO capacity level (0 = none).", func(r *exportRun) *float64 { return zero(r.cap.RecOutTokPerS) }},
		{"ibench_peak_out_tok_per_s", "Highest output tokens per second of any load level.", func(r *exportRun) *float64 { return r.cap.PeakOutTokPerS }},
		{"ibench_ttft_p95_ms_at_slo", "TTFT p95 in ms at the SLO capacity level.", func(r *exportRun) *float64 { return r.cap.RecTTFTp95 }},
		{"ibench_run_timestamp_seconds", "End time of the run (Unix seconds).", func(r *exportRun) *float64 {
			t, err := time.Parse(time.RFC3339, r.when)
			if err != nil {
				return nil
			}
			return pf(float64(t.Unix()))
		}},
	}
	var sb strings.Builder
	for _, g := range gauges {
		fmt.Fprintf(&sb, "# HELP %s %s\n# TYPE %s gauge\n", g.name, g.help, g.name)
		for _, r := range runs {
			if v := g.val(r); v != nil {
				fmt.Fprintf(&sb, "%s%s %g\n", g.name, promLabels(r), *v)
			}
		}
	}
	return sb.String()
}

func (s *server) promMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Write([]byte(promText(exportRuns(s.runsDir()))))
}
