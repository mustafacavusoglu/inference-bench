// ibench — Inference Bench: load-test and measure LLM inference endpoints (vLLM / OpenAI-compatible).
package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

//go:embed web
var webFS embed.FS

//go:embed assets/sharegpt.jsonl
var sharegptData []byte

var version = "dev" // set with -ldflags "-X main.version=..."

func mustRead(p string) []byte {
	b, err := webFS.ReadFile(p)
	if err != nil {
		panic(err)
	}
	return b
}

func itoa(n int) string { return strconv.Itoa(n) }

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

const usage = `ibench — Inference Bench

  ibench serve  [-addr :8080] [-data ./ibench-data]      web UI + API (DATA_DIR env also works)
  ibench run    -f config.json [-o run.json] [-html report.html] [-fail-under N]
                                                          exit 3 if the SLO capacity level is below N (or no level meets the SLO)
  ibench run    -f multi.json [-o outdir]                 config with "targets": one run per target (in order, or
                                                          all at once with "parallel": true), writes <target>.json,
                                                          summary.json and comparison.html into outdir;
                                                          "comparisons" adds compare-<name>.html per comparison
                                                          (exit 3 if a member falls below its "baseline" by > max_drop %)
  ibench sweep  -f sweep.json [-o outdir]                 start the server in podman/docker once per flag variant (or patch
                                                          an OpenShift InferenceService/Deployment, "runtime": "openshift"),
                                                          benchmark each, write comparison.html + summary.json
  ibench report run.json [run2.json ...] > report.html    one run, or a comparison
  ibench report -f report.json > report.html              custom report: chosen run files and metrics
  ibench report [-o report.html] ...                      write to a file instead of stdout
  ibench report -csv run.json [run2.json ...] [-o x.csv]  one CSV row per run x level (with -f: the metrics of report.json too)
  ibench compare old-run.json new-run.json [-max-drop 10] regression gate: exit 3 if SLO capacity or tok/s at SLO fell > N %
  ibench report -metrics                                  list the metric names for report.json
  ibench mock   [-addr :8000] [-model mock-model] [-speed 1] [-lora a,b]   fake vLLM server for demos/tests
  ibench version                                          (also -v, --version)
  ibench help                                             (also -h, --help)

API key for "run": "endpoint.api_key" in the config or IBENCH_API_KEY env.
Bearer token for a custom "prometheus.url" in "run": IBENCH_PROM_TOKEN env.
"serve" env: IBENCH_TOKEN (API needs this bearer token), IBENCH_HOSTS (names it may be opened by without a token),
             IBENCH_NAMESPACES, IBENCH_BEHIND_PROXY, IBENCH_ADMINS.
"serve" also exposes GET /metrics (Prometheus) and GET /api/discover?namespace=X (in-cluster model list).
"{id}" in the -o file name of "run" becomes a new run id: -o /data/runs/nightly-{id}.json.
Extra headers for "run": "endpoint.headers": {"X-Name": "value"}; ${VAR} in a value is read from the env.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	switch os.Args[1] {
	case "serve":
		addr := fs.String("addr", ":8080", "listen address")
		dir := fs.String("data", envOr("DATA_DIR", "ibench-data"), "data directory (runs, datasets)")
		fs.Parse(os.Args[2:])
		s, err := newServer(*dir)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("ibench %s serving on %s (data: %s)", version, *addr, *dir)
		if exposedWithoutAuth(*addr) {
			log.Printf("UYARI: %s her ağ arayüzünden erişilebilir ve kimlik doğrulama yok. IBENCH_TOKEN ayarlayın veya -addr 127.0.0.1:8080 kullanın.", *addr)
		}
		srv := &http.Server{Addr: *addr, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}
		log.Fatal(srv.ListenAndServe())
	case "run":
		cfgPath := fs.String("f", "", "config JSON file (required)")
		out := fs.String("o", "", "run JSON output (default run-<id>.json)")
		html := fs.String("html", "", "also write an HTML report")
		failUnder := fs.Float64("fail-under", 0, "exit 3 if the SLO capacity level is below this (CI gate)")
		fs.Parse(os.Args[2:])
		if !(*failUnder >= 0) { // also refuses NaN
			log.Print("-fail-under 0 veya pozitif bir sayı olmalı")
			os.Exit(2)
		}
		os.Exit(runCLIGate(*cfgPath, *out, *html, *failUnder))
	case "sweep":
		cfgPath := fs.String("f", "", "sweep config JSON file (required)")
		out := fs.String("o", "", "output directory (default sweep-<id>)")
		fs.Parse(os.Args[2:])
		os.Exit(sweepCLI(*cfgPath, *out))
	case "report":
		spec := fs.String("f", "", "report file: title, run files, metrics (see README)")
		list := fs.Bool("metrics", false, "list the metric names for a report file")
		out := fs.String("o", "", "write the report to this file (default stdout)")
		asCSV := fs.Bool("csv", false, "write CSV (one row per run x level) instead of HTML")
		files, _ := parseInterspersed(fs, os.Args[2:])
		if *asCSV {
			os.Exit(reportCSVCLI(*spec, *out, files))
		}
		os.Exit(reportCLI(*spec, *list, *out, files))
	case "compare":
		os.Exit(compareCLI(os.Args[2:]))
	case "mock":
		addr := fs.String("addr", ":8000", "listen address")
		model := fs.String("model", "mock-model", "model id")
		speed := fs.Float64("speed", 1, "slowdown factor (>1 = slower GPU)")
		lora := fs.String("lora", "", "comma-separated extra model ids (LoRA adapters) for /v1/models")
		fs.Parse(os.Args[2:])
		log.Printf("ibench mock %q on %s (speed %g)", *model, *addr, *speed)
		m := newMock(*model, *speed)
		if *lora != "" {
			m.loras = strings.Split(*lora, ",")
		}
		log.Fatal(http.ListenAndServe(*addr, m.handler()))
	case "version", "-v", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func sweepCLI(cfgPath, out string) int {
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		log.Print("config: ", err)
		return 2
	}
	sc, err := parseSweepConfig(b)
	if err != nil {
		log.Print(err)
		return 2
	}
	if out == "" {
		out = "sweep-" + newRunID()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var rt containerRuntime = cliRuntime{bin: sc.Server.Runtime}
	if sc.Server.Runtime == "openshift" {
		ort, err := newOpenShiftRuntime(ctx, sc.Server)
		if err != nil {
			log.Print("hata: ", err)
			return 1
		}
		// printed so the args can be put back by hand if the process is killed (SIGKILL) mid-sweep
		log.Printf("%s %s/%s, konteyner %q, özgün argümanlar: %q", sc.Server.Kind, sc.Server.Namespace, sc.Server.Name, ort.s.Container, ort.Orig)
		rt = ort
	}
	sum, err := runSweep(ctx, sc, rt, out, envOr("DATA_DIR", "ibench-data"), log.Printf)
	if sum != nil {
		printSweep(os.Stdout, sum)
		if sum.Best != "" {
			log.Printf("öneri: %s", sum.Best)
		}
		log.Printf("çıktılar: %s (summary.json, comparison.html, <variant>.json)", out)
	}
	if err != nil {
		log.Print("hata: ", err)
	}
	return sweepExit(sum, err)
}

// sweepExit: 0 only when every variant is done and nothing failed after the variants (restore, summary).
func sweepExit(sum *SweepSummary, err error) int {
	if err != nil || sum == nil || len(sum.Results) == 0 {
		return 1
	}
	for _, r := range sum.Results {
		if r.Status != "done" {
			return 1
		}
	}
	return 0
}

func reportCLI(spec string, list bool, out string, files []string) int {
	if list {
		fmt.Print(metricList())
		return 0
	}
	var runs [][]byte
	var view []byte
	var err error
	switch {
	case spec != "" && len(files) > 0:
		err = fmt.Errorf("-f ile birlikte run dosyası verilmez; dosyaları report.json içindeki runs'a yazın")
	case spec != "":
		runs, view, err = loadReportSpec(spec)
	case len(files) == 0:
		err = fmt.Errorf("en az bir run JSON dosyası verin (veya -f report.json)")
	}
	for _, f := range files {
		if err != nil {
			break
		}
		var b []byte
		if b, err = loadRunFile(f); err == nil {
			runs = append(runs, b)
		}
	}
	if err != nil {
		log.Print(err)
		return 2
	}
	html := renderReportView(runs, view)
	if out == "" {
		os.Stdout.Write(html)
		return 0
	}
	if err := os.WriteFile(out, html, 0o644); err != nil {
		log.Print("rapor yazılamadı: ", err)
		return 1
	}
	return 0
}

// checkWritable fails early when path cannot be created, so a long run does not end in a lost result.
func checkWritable(path string) error {
	if notRegular(path) { // /dev/null, a pipe: opened as they are; a directory fails here
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		return f.Close()
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".ibench-yazma-denemesi-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}

func runCLI(cfgPath, out, html string) int { return runCLIGate(cfgPath, out, html, 0) }

// runCLIGate is runCLI with the -fail-under gate: exit 3 when the SLO capacity level is below failUnder.
func runCLIGate(cfgPath, out, html string, failUnder float64) int {
	if cfgPath == "" {
		log.Print("config dosyası gerekli: -f config.json")
		return 2
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		log.Print("config: ", err)
		return 2
	}
	if mc, multi, err := parseMulti(b); err != nil {
		log.Print(err)
		return 2
	} else if multi {
		return multiCLI(mc, cfgPath, out, html, failUnder)
	}
	cfg, err := parseConfig(b)
	if err != nil {
		log.Print(err)
		return 2
	}
	if err := cliEnv(&cfg); err != nil {
		log.Print(err)
		return 2
	}
	id := newRunID()
	out = strings.ReplaceAll(out, "{id}", id) // -o /data/runs/nightly-{id}.json: a new dated file per scheduled run
	html = strings.ReplaceAll(html, "{id}", id)
	if out == "" {
		out = "run-" + id + ".json"
	} else if base := strings.TrimSuffix(filepath.Base(out), ".json"); safeID.MatchString(base) {
		id = base // serve lists a run file only when its name equals its id (-o /data/runs/<id>.json)
	}
	for _, p := range []string{out, html} {
		if p == "" {
			continue
		}
		if err := checkWritable(p); err != nil {
			log.Printf("çıktı dosyası yazılamıyor: %v", err)
			return 2
		}
	}
	var saveErr error
	rn := NewRunner(id, cfg, envOr("DATA_DIR", "ibench-data"), saveRunTo(out, &saveErr))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopLog := logProgress(false, rn)
	rn.Run(ctx)
	stopLog()

	r := rn.run
	printStages(os.Stdout, r)
	printPlan(os.Stdout, r, nil)
	for _, w := range r.Warnings {
		log.Print("uyarı: ", w)
	}
	log.Printf("durum: %s → %s", r.Status, out)
	code := 0
	if saveErr != nil {
		code = 1 // the last save failed: the run file is missing or stale
	}
	if html != "" {
		if err := os.WriteFile(html, renderReport([][]byte{r.JSON()}), 0o644); err != nil {
			log.Print("html rapor yazılamadı: ", err)
			code = 1
		}
	}
	if r.Status != "done" {
		if r.Error != nil {
			log.Print("hata: ", *r.Error)
		}
		return 1
	}
	if code == 0 && underCapacity(r, failUnder) {
		logUnder(r, failUnder)
		return exitGate
	}
	return code
}

// cliEnv fills what only the CLI reads from the environment: the API key, the Prometheus token and ${VAR} in headers.
func cliEnv(cfg *Config) error {
	if cfg.Endpoint.APIKey == "" {
		cfg.Endpoint.APIKey = os.Getenv("IBENCH_API_KEY")
	}
	cfg.Prometheus.Token = os.Getenv("IBENCH_PROM_TOKEN") // only for a custom prometheus.url
	return expandHeaderEnv(cfg.Endpoint.Headers)
}

// logProgress logs the progress of every running runner each 5 s on stderr until the returned func is called.
func logProgress(named bool, rns ...*Runner) (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				for _, rn := range rns {
					var p Progress
					var st, name string
					rn.run.update(func() { p, st, name = rn.run.Progress, rn.run.Status, rn.run.Name })
					if st != "running" {
						continue
					}
					prefix := ""
					if named {
						prefix = name + ": "
					}
					log.Printf("%s%s  aşama %d/%d  seviye %g  %d/%d", prefix, p.Phase, p.Stage, p.Total, p.Level, p.Done, p.Of)
				}
			}
		}
	}()
	return func() { close(done) }
}

// printStages writes the per-level table of one run (stdout of "ibench run").
func printStages(w io.Writer, r *Run) {
	if r.Config.itemsAPI() {
		printItemsStages(w, r)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "seviye\tistek/s\tçıkış tok/s\tTTFT p50\tTTFT p95\tTPOT p50\tTPOT p95\tgoodput\thata\t")
	rec := recommend(r)
	for _, s := range r.Stages {
		if s.TTFT == nil {
			fmt.Fprintf(tw, "%g\t-\t-\t-\t-\t-\t-\t-\t%d\t\n", s.Level, s.Errors)
			continue
		}
		tpot50, tpot95 := 0.0, 0.0
		if s.TPOT != nil {
			tpot50, tpot95 = s.TPOT.P50, s.TPOT.P95
		}
		mark := ""
		if rec != nil && rec.Level == s.Level {
			mark = " ← SLO içi en yüksek"
		}
		fmt.Fprintf(tw, "%g\t%.2f\t%.0f\t%.0f\t%.0f\t%.1f\t%.1f\t%.0f%%\t%d\t%s\n", s.Level, s.ReqPerS, s.OutTokPerS,
			s.TTFT.P50, s.TTFT.P95, tpot50, tpot95, s.GoodputPct, s.Errors, mark)
	}
	tw.Flush()
	printSearch(w, r)
}

// multiCLI runs a config with "targets": out is a directory with <target>.json, summary.json, comparison.html
// and compare-<slug>.html per entry of "comparisons" (their files are relative to cfgPath's directory).
func multiCLI(mc MultiConfig, cfgPath, out, html string, failUnder float64) int {
	if html != "" {
		log.Print("targets olan config'de -html kullanılmaz: karşılaştırma raporu <çıktı dizini>/comparison.html dosyasına yazılır")
		return 2
	}
	if err := loadComparisonFiles(mc.Comparisons, filepath.Dir(cfgPath), mc.Targets); err != nil {
		log.Print(err)
		return 2
	}
	for i := range mc.Targets {
		if err := cliEnv(&mc.Targets[i]); err != nil {
			log.Printf("%s: %v", mc.Targets[i].Name, err)
			return 2
		}
	}
	gid := newRunID()
	out = strings.ReplaceAll(out, "{id}", gid)
	if out == "" {
		out = "multi-" + gid
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		log.Printf("çıktı dizini oluşturulamadı: %v", err)
		return 2
	}
	if err := checkWritable(filepath.Join(out, "summary.json")); err != nil {
		log.Printf("çıktı dizini yazılamıyor: %v", err)
		return 2
	}
	saveErrs := make([]error, len(mc.Targets))
	rns := groupRunners(mc, gid, func(i int, cfg Config) *Runner {
		return NewRunner(mc.Slugs[i], cfg, envOr("DATA_DIR", "ibench-data"), saveRunTo(filepath.Join(out, mc.Slugs[i]+".json"), &saveErrs[i]))
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mode := "sırayla"
	if mc.Parallel {
		mode = "aynı anda"
		log.Print("uyarı: hedefler aynı anda koşuyor; istemcinin CPU'su ve ağı paylaşılıyor")
	}
	log.Printf("%d hedef %s ölçülüyor → %s", len(rns), mode, out)
	stopLog := logProgress(true, rns...)
	runGroup(ctx, rns, mc.Parallel)
	stopLog()

	sum := GroupSummary{ID: gid, Name: mc.Name, Parallel: mc.Parallel, Created: nowISO(), Sweep: mc.Sweep}
	var runs [][]byte
	done := map[string][]byte{} // run JSON of the targets that finished "done" (comparisons)
	code, under := 0, false
	for i, rn := range rns {
		b := rn.run.JSON() // snapshot: telemetry may still be finishing
		var r Run
		json.Unmarshal(b, &r)
		sum.Targets = append(sum.Targets, targetResult(&r, mc.Slugs[i]+".json"))
		if len(r.Stages) > 0 {
			runs = append(runs, b)
			if err := os.WriteFile(filepath.Join(out, mc.Slugs[i]+".html"), renderReport([][]byte{b}), 0o644); err != nil {
				log.Printf("%s.html yazılamadı: %v", mc.Slugs[i], err)
				code = 1
			}
		}
		if r.Status == "done" {
			done[r.Name] = b
		}
		fmt.Printf("\n%s (%s)\n", r.Name, r.Status)
		if len(r.Stages) > 0 {
			printStages(os.Stdout, &r)
			printPlan(os.Stdout, &r, nil)
		}
		if r.Status == "done" && underCapacity(&r, failUnder) {
			logUnder(&r, failUnder)
			under = true
		}
		for _, w := range r.Warnings {
			if w != fmt.Sprintf(parallelWarning, len(rns)) { // logged once above
				log.Printf("uyarı: %s: %s", r.Name, w)
			}
		}
		if r.Error != nil {
			log.Printf("hata: %s: %s", r.Name, *r.Error)
		}
		if (r.Status != "done" && r.Status != "skipped") || saveErrs[i] != nil {
			code = 1
		}
	}
	if len(runs) == 0 && code == 0 { // every input length was skipped
		log.Print("hata: hiçbir hedef ölçülmedi")
		code = 1
	}
	fmt.Println()
	printTargets(os.Stdout, sum)
	gateFailed := false
	if len(mc.Comparisons) > 0 {
		var err error
		if sum.Comparisons, gateFailed, err = runComparisons(os.Stdout, out, mc.Comparisons, done); err != nil {
			code = 1
		}
	}
	if err := writeJSONFile(filepath.Join(out, "summary.json"), sum); err != nil {
		log.Print("summary.json yazılamadı: ", err)
		code = 1
	}
	if len(runs) > 0 {
		if err := os.WriteFile(filepath.Join(out, "comparison.html"), renderReport(runs), 0o644); err != nil {
			log.Print("comparison.html yazılamadı: ", err)
			code = 1
		}
	}
	if len(sum.Comparisons) > 0 {
		printComparisons(os.Stdout, sum.Comparisons)
	}
	files := "summary.json, comparison.html, <hedef>.json, <hedef>.html"
	if len(sum.Comparisons) > 0 {
		files += ", compare-<karşılaştırma>.html"
	}
	log.Printf("çıktılar: %s (%s)", out, files)
	if code == 0 && (under || gateFailed) {
		return exitGate
	}
	return code
}
