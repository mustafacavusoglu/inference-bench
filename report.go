package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// renderReport fills web/report.html with plotly.js and the runs' JSON.
func renderReport(runs [][]byte) []byte { return renderReportView(runs, nil) }

// renderReportView also embeds a report view (title, run names, chosen metrics; nil = default report).
// Every JSON payload goes through json.HTMLEscape, so a hand-written run file cannot close the <script> tag,
// and one strings.Replacer pass means a placeholder inside a payload is never substituted.
func renderReportView(runs [][]byte, view []byte) []byte {
	var data bytes.Buffer
	data.WriteByte('[')
	for i, r := range runs {
		if i > 0 {
			data.WriteByte(',')
		}
		json.HTMLEscape(&data, r)
	}
	data.WriteByte(']')
	var v bytes.Buffer
	if view == nil {
		view = []byte("null")
	}
	json.HTMLEscape(&v, view)
	return []byte(strings.NewReplacer(
		"/*PLOTLY*/", string(mustRead("web/plotly.min.js")),
		"/*RUNS*/", data.String(),
		"/*VIEW*/", v.String(),
	).Replace(string(mustRead("web/report.html"))))
}

// ---------------------------------------------------------------- custom report (ibench report -f report.json)

type metricDef struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Unit   string `json:"unit"`
	Digits int    `json:"digits"`
}

// reportMetrics: the stage fields a report file may ask for (key = JSON path in stages[]).
var reportMetrics = func() map[string]metricDef {
	m := map[string]metricDef{}
	add := func(k, label, unit string, digits int) { m[k] = metricDef{k, label, unit, digits} }
	add("out_tok_per_s", "Çıkış tok/s", "token / s", 0)
	add("steady_out_tok_per_s", "Kararlı çıkış tok/s", "token / s", 0)
	add("in_tok_per_s", "Giriş tok/s", "token / s", 0)
	add("total_tok_per_s", "Toplam tok/s", "token / s", 0)
	add("req_per_s", "İstek/s", "istek / s", 2)
	add("items_per_s", "Öğe/s (embedding metni ya da rerank dokümanı)", "öğe / s", 1)
	add("user_tok_per_s", "Kullanıcı başına tok/s", "token / s", 1)
	add("goodput_pct", "Goodput", "%", 0)
	add("goodput_rps", "Goodput istek/s", "istek / s", 2)
	add("errors", "Hatalı istek", "istek", 0)
	add("in_tokens_mean", "Ortalama giriş token", "token", 0)
	add("out_tokens_mean", "Ortalama çıkış token", "token", 0)
	add("tool_call_pct", "Tool call oranı", "%", 0)
	for _, d := range []struct {
		k, label, unit string
		digits         int
	}{{"ttft", "TTFT", "ms", 0}, {"tpot", "TPOT", "ms / token", 1}, {"itl", "ITL", "ms", 1}, {"e2e", "E2E", "ms", 0},
		{"ttfo", "TTFO", "ms", 0}, {"decode", "Decode", "ms", 0}, {"client_queue", "İstemci kuyruğu", "ms", 0}} {
		for _, p := range []string{"mean", "min", "max", "p50", "p90", "p95", "p99"} {
			add(d.k+"."+p, d.label+" "+p, d.unit, d.digits)
		}
	}
	for _, d := range [][2]string{{"queue_ms", "kuyruk"}, {"prefill_ms", "prefill"}, {"decode_ms", "decode"}, {"ttft_ms", "TTFT"}, {"e2e_ms", "E2E"}} {
		add("server."+d[0], "Sunucu "+d[1], "ms", 0)
	}
	add("server.prefix_hit_pct", "Prefix cache isabeti", "%", 0)
	add("server.preemptions", "Preemption", "adet", 0)
	add("server.kv_cache_max_pct", "KV cache max", "%", 0)
	add("server.kv_cache_mean_pct", "KV cache ort.", "%", 0)
	add("server.waiting_max", "vLLM kuyrukta max", "istek", 0)
	add("server.running_max", "vLLM çalışan max", "istek", 0)
	add("gpu.util_mean", "GPU kullanımı ort.", "%", 0)
	add("gpu.util_max", "GPU kullanımı max", "%", 0)
	add("gpu.mem_used_gb_max", "GPU bellek max", "GB", 1)
	add("gpu.power_w_mean", "GPU güç ort.", "W", 0)
	add("network_ms", "Ağ/proxy ms", "ms", 1)
	add("client.cpu_pct_max", "İstemci CPU max", "%", 0)
	add("client.rx_mbps_max", "İstemci alınan max", "Mbit/s", 2)
	add("client.tx_mbps_max", "İstemci gönderilen max", "Mbit/s", 2)
	add("client.lag_ms_p99", "İstemci zamanlayıcı gecikmesi p99", "ms", 1)
	return m
}()

const maxReportRuns = 8 // the report has 8 series colours

type reportSpec struct {
	Title   string    `json:"title"`
	Runs    []specRun `json:"runs"`
	Metrics []string  `json:"metrics"`
	Plan    *PlanCfg  `json:"plan,omitempty"` // capacity plan for the report (capacity.go); overrides config.plan of the runs
	// Sections: render order of the custom report (reportSections); empty = summary, charts, table.
	Sections []string `json:"sections"`
	// Baseline: the File of the reference member (a comparison's baseline); not settable from report.json.
	Baseline string `json:"-"`
}

var reportSections = []string{"summary", "charts", "table", "insights", "timeline", "kpis"}

// specRun is "run.json" or {"file": "run.json", "name": "label in the report"}.
type specRun struct {
	File string `json:"file"`
	Name string `json:"name"`
}

func (r *specRun) UnmarshalJSON(b []byte) error {
	if json.Unmarshal(b, &r.File) == nil {
		return nil
	}
	type plain specRun
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode((*plain)(r))
}

// loadRunFile reads one run file through the typed Run (like the server does), so a hand-written file
// cannot put markup into numeric fields; the report only ever sees what Run marshals.
func loadRunFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, importLimit+1)) // /dev/zero or a huge file must not fill the memory
	if err != nil {
		return nil, err
	}
	if len(b) > importLimit {
		return nil, fmt.Errorf("%s: run dosyası %d MB'tan büyük", path, importLimit>>20)
	}
	r, err := parseRunBytes(b, path)
	if err != nil {
		return nil, err
	}
	return r.JSON(), nil
}

// parseRunBytes is the typed decoding behind loadRunFile; label prefixes the error messages.
func parseRunBytes(b []byte, label string) (*Run, error) {
	var probe struct {
		Config json.RawMessage `json:"config"`
		Stages json.RawMessage `json:"stages"`
	}
	r := &Run{}
	err := json.Unmarshal(b, &probe)
	if err == nil {
		err = json.Unmarshal(b, r)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: run JSON değil: %w", label, err)
	}
	if len(probe.Config) == 0 || string(probe.Config) == "null" || len(probe.Stages) == 0 || string(probe.Stages) == "null" {
		return nil, fmt.Errorf("%s: run dosyası değil (config/stages yok)", label)
	}
	scrubURLs(r)
	return r, nil
}

// loadReportSpec reads a report file and returns the run files and the view for renderReportView.
// Relative run paths are relative to the report file's directory.
func loadReportSpec(path string) (runs [][]byte, view []byte, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var sp reportSpec
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&sp); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if d.More() {
		return nil, nil, fmt.Errorf("%s: JSON nesnesinden sonra fazladan veri var", path)
	}
	return buildReportView(sp, path, func(f string) ([]byte, error) {
		if !filepath.IsAbs(f) {
			f = filepath.Join(filepath.Dir(path), f)
		}
		return loadRunFile(f)
	})
}

// buildReportView validates a report spec and returns its runs and view. load turns specRun.File into run JSON
// (a path for report.json, a run id for the server); label prefixes the error messages.
func buildReportView(sp reportSpec, label string, load func(file string) ([]byte, error)) (runs [][]byte, view []byte, err error) {
	if len(sp.Runs) == 0 || len(sp.Runs) > maxReportRuns {
		return nil, nil, fmt.Errorf("%s: runs 1–%d dosya olmalı (%d verildi)", label, maxReportRuns, len(sp.Runs))
	}
	v := struct {
		Title    string      `json:"title"`
		Names    []string    `json:"names"`
		Metrics  []metricDef `json:"metrics"`
		Plan     *PlanCfg    `json:"plan,omitempty"`
		Sections []string    `json:"sections,omitempty"`
		Baseline *int        `json:"baseline,omitempty"` // index in runs: the reference of the "Fark" table
	}{Title: sp.Title, Metrics: []metricDef{}, Plan: sp.Plan}
	if err := validatePlanCfg(sp.Plan); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	for i, r := range sp.Runs {
		if sp.Baseline != "" && r.File == sp.Baseline {
			v.Baseline = ptr(i)
		}
		if r.File == "" {
			return nil, nil, fmt.Errorf("%s: runs içinde dosya adı boş", label)
		}
		run, err := load(r.File)
		if err != nil {
			return nil, nil, err
		}
		runs = append(runs, run)
		v.Names = append(v.Names, r.Name)
	}
	seen := map[string]bool{}
	for _, k := range sp.Metrics {
		m, ok := reportMetrics[k]
		if !ok {
			return nil, nil, fmt.Errorf("%s: bilinmeyen metrik %q (geçerli metrikler: ibench report -metrics)", label, k)
		}
		if seen[k] {
			return nil, nil, fmt.Errorf("%s: metrik iki kez yazılmış: %q", label, k)
		}
		seen[k] = true
		v.Metrics = append(v.Metrics, m)
	}
	seenSec := map[string]bool{}
	for _, k := range sp.Sections {
		if !slices.Contains(reportSections, k) {
			return nil, nil, fmt.Errorf("%s: bilinmeyen bölüm %q (geçerli: %s)", label, k, strings.Join(reportSections, ", "))
		}
		if seenSec[k] {
			return nil, nil, fmt.Errorf("%s: bölüm iki kez yazılmış: %q", label, k)
		}
		seenSec[k] = true
	}
	v.Sections = sp.Sections
	view, err = json.Marshal(v)
	return runs, view, err
}

// metricList is the output of "ibench report -metrics".
func metricList() string {
	keys := make([]string, 0, len(reportMetrics))
	for k := range reportMetrics {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		m := reportMetrics[k]
		fmt.Fprintf(&sb, "%-26s %s (%s)\n", k, m.Label, m.Unit)
	}
	return sb.String()
}
