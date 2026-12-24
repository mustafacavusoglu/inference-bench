package main

// CI helpers: "ibench compare" (regression gate between two runs), the -fail-under gate of "ibench run",
// and the CSV export of "ibench report -csv".

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"
)

const exitGate = 3 // the run is fine, but a capacity gate (-fail-under, compare -max-drop) failed

// ---------------------------------------------------------------- -fail-under

// underCapacity reports whether r misses the gate: SLO capacity level below n, or no level in the SLO (n > 0).
func underCapacity(r *Run, n float64) bool {
	if n <= 0 {
		return false
	}
	rec := recommend(r)
	return rec == nil || rec.Level < n
}

func logUnder(r *Run, n float64) {
	if rec := recommend(r); rec == nil {
		log.Printf("eşik altında: %s: SLO'yu sağlayan yük seviyesi yok (-fail-under %g)", r.Name, n)
	} else {
		log.Printf("eşik altında: %s: SLO kapasitesi %g < %g (-fail-under)", r.Name, rec.Level, n)
	}
}

// ---------------------------------------------------------------- ibench compare

func loadRun(path string) (*Run, error) {
	b, err := loadRunFile(path)
	if err != nil {
		return nil, err
	}
	r := &Run{}
	return r, json.Unmarshal(b, r)
}

// parseInterspersed parses flags that may come before or after the positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) (pos []string, err error) {
	for {
		if err = fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func compareCLI(args []string) int {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	maxDrop := fs.Float64("max-drop", 10, "SLO kapasitesi veya SLO'daki tok/s bu yüzdeden fazla düşerse çıkış kodu 3")
	files, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(files) != 2 || !(*maxDrop >= 0) { // !(>=) also refuses NaN
		log.Print("kullanım: ibench compare base.json new.json [-max-drop 10]")
		return 2
	}
	var rs [2]*Run
	for i, f := range files {
		if rs[i], err = loadRun(f); err != nil {
			log.Print(err)
			return 2
		}
	}
	if rs[0].Config.apiKind() != rs[1].Config.apiKind() {
		log.Printf("API türleri farklı (%s / %s): karşılaştırılamaz", rs[0].Config.apiKind(), rs[1].Config.apiKind())
		return 2
	}
	if rs[0].Config.Load.Mode != rs[1].Config.Load.Mode {
		log.Printf("yük modları farklı (%s / %s): karşılaştırılamaz", rs[0].Config.Load.Mode, rs[1].Config.Load.Mode)
		return 2
	}
	if rs[0].Config.itemsAPI() && oldRates(rs[0]) != oldRates(rs[1]) {
		log.Print("karşılaştırılamaz: " + oldRatesReason)
		return 2
	}
	if compareRuns(os.Stdout, rs[0], rs[1], *maxDrop) {
		return exitGate
	}
	return 0
}

// pct is the change of b against a in percent; nil when a is missing or 0.
func pct(a, b *float64) *float64 {
	if a == nil || b == nil || *a == 0 {
		return nil
	}
	return pf((*b - *a) / *a * 100)
}

// compareRuns prints the base/new/change table and returns true when SLO capacity or tok/s at SLO fell more than maxDrop %.
func compareRuns(w io.Writer, base, cur *Run, maxDrop float64) (failed bool) {
	bc, nc := capacityOf(base), capacityOf(cur)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintf(tw, "metrik\t%s (base)\t%s (yeni)\tdeğişim\t\n", termSafe(base.Name), termSafe(cur.Name))
	row := func(label string, a, b *float64, f string, gated bool) {
		ch, flag := "-", ""
		if a != nil && b == nil && gated { // had a capacity, now none: counts as a 100% drop
			ch = "-100.0%"
		} else if p := pct(a, b); p != nil {
			ch = fmt.Sprintf("%+.1f%%", *p)
		}
		if gated && a != nil && *a > 0 {
			drop := 100.0
			if b != nil {
				drop = (*a - *b) / *a * 100
			}
			if drop > maxDrop {
				flag, failed = "  ← DÜŞÜŞ", true
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s%s\t\n", label, num(a, f), num(b, f), ch, flag)
	}
	row("SLO içi kapasite seviyesi", bc.RecLevel, nc.RecLevel, "%g", true)
	if base.Config.itemsAPI() { // embeddings / rerank: items per second and E2E instead of tok/s and TTFT
		row("SLO'da öğe/s", bc.RecItemsPerS, nc.RecItemsPerS, "%.1f", true)
		row("tepe öğe/s", bc.PeakItemsPerS, nc.PeakItemsPerS, "%.1f", false)
	} else {
		row("SLO'da çıkış tok/s", bc.RecOutTokPerS, nc.RecOutTokPerS, "%.0f", true)
		row("tepe çıkış tok/s", bc.PeakOutTokPerS, nc.PeakOutTokPerS, "%.0f", false)
	}
	for _, bs := range base.Stages {
		for _, ns := range cur.Stages {
			if bs.Level == ns.Level && bs.ItemsPerS != nil && ns.ItemsPerS != nil && bs.E2E != nil && ns.E2E != nil {
				row(fmt.Sprintf("E2E p95 ms @ %g", bs.Level), &bs.E2E.P95, &ns.E2E.P95, "%.0f", false)
			}
			if bs.Level != ns.Level || bs.TTFT == nil || ns.TTFT == nil {
				continue
			}
			row(fmt.Sprintf("TTFT p95 ms @ %g", bs.Level), &bs.TTFT.P95, &ns.TTFT.P95, "%.0f", false)
			if bs.TPOT != nil && ns.TPOT != nil {
				row(fmt.Sprintf("TPOT p95 ms @ %g", bs.Level), &bs.TPOT.P95, &ns.TPOT.P95, "%.1f", false)
			}
		}
	}
	tw.Flush()
	if failed {
		fmt.Fprintf(w, "\nSONUÇ: gerileme var, SLO kapasitesi veya SLO'daki tok/s izin verilen düşüşü (%%%g) aştı.\n", maxDrop)
	} else {
		fmt.Fprintf(w, "\nSONUÇ: gerileme yok (eşik %%%g).\n", maxDrop)
	}
	return failed
}

// ---------------------------------------------------------------- ibench report -csv

// csvDefault are the columns every CSV has (keys as in "ibench report -metrics"); a report file adds its metrics.
var csvDefault = []string{"requests", "ok", "errors", "req_per_s", "out_tok_per_s", "steady_out_tok_per_s",
	"ttft.p50", "ttft.p95", "tpot.p50", "tpot.p95", "e2e.p95", "goodput_pct"}

// stageValue reads a dotted metric key ("ttft.p95") from the stage's JSON; "" when missing or null.
func stageValue(m map[string]any, key string) string {
	var v any = m
	for _, p := range strings.Split(key, ".") {
		mm, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = mm[p]
	}
	if n, ok := v.(float64); ok {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return ""
}

// writeCSV writes one row per run × level. names[i] (if not empty) replaces the run name; extra are the metrics of a report file.
func writeCSV(w io.Writer, runs []*Run, names []string, extra []string) error {
	cols := append([]string{}, csvDefault...)
	for _, k := range extra {
		dup := false
		for _, c := range cols {
			dup = dup || c == k
		}
		if !dup {
			cols = append(cols, k)
		}
	}
	cw := csv.NewWriter(w)
	cw.Write(append([]string{"run", "mode", "level", "slo_capacity"}, cols...))
	for i, r := range runs {
		name := r.Name
		if i < len(names) && names[i] != "" {
			name = names[i]
		}
		rec := recommend(r)
		for j := range r.Stages {
			s := &r.Stages[j]
			b, _ := json.Marshal(s)
			var m map[string]any
			json.Unmarshal(b, &m)
			row := []string{csvSafe(name), r.Config.Load.Mode, strconv.FormatFloat(s.Level, 'f', -1, 64), strconv.FormatBool(rec == s)}
			for _, c := range cols {
				row = append(row, stageValue(m, c))
			}
			cw.Write(row)
		}
	}
	cw.Flush()
	return cw.Error()
}

// reportCSVCLI is "ibench report -csv": run files as arguments, or -f report.json (its metrics become columns).
func reportCSVCLI(spec, out string, files []string) int {
	var raw [][]byte
	var names, extra []string
	switch {
	case spec != "" && len(files) > 0:
		log.Print("-f ile birlikte run dosyası verilmez; dosyaları report.json içindeki runs'a yazın")
		return 2
	case spec != "":
		runs, view, err := loadReportSpec(spec)
		if err != nil {
			log.Print(err)
			return 2
		}
		var v struct {
			Names   []string    `json:"names"`
			Metrics []metricDef `json:"metrics"`
		}
		json.Unmarshal(view, &v)
		raw, names = runs, v.Names
		for _, m := range v.Metrics {
			extra = append(extra, m.Key)
		}
	case len(files) == 0:
		log.Print("en az bir run JSON dosyası verin (veya -f report.json)")
		return 2
	default:
		for _, f := range files {
			b, err := loadRunFile(f)
			if err != nil {
				log.Print(err)
				return 2
			}
			raw = append(raw, b)
		}
	}
	runs := make([]*Run, len(raw))
	for i, b := range raw {
		runs[i] = &Run{}
		if err := json.Unmarshal(b, runs[i]); err != nil {
			log.Print(err)
			return 2
		}
	}
	dst := io.Writer(os.Stdout)
	if out != "" {
		f, err := os.Create(out)
		if err != nil {
			log.Print("CSV yazılamadı: ", err)
			return 1
		}
		defer f.Close()
		dst = f
	}
	if err := writeCSV(dst, runs, names, extra); err != nil {
		log.Print("CSV yazılamadı: ", err)
		return 1
	}
	return 0
}

// csvSafe keeps a spreadsheet from running a cell as a formula (=, +, -, @, tab, CR at the start).
func csvSafe(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

// termSafe drops control characters (ANSI escapes, fake lines) from run names printed to the terminal.
func termSafe(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, v)
}
