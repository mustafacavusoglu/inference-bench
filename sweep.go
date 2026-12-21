package main

// Server-parameter sweep: start the inference server in a container (podman or docker) once per
// variant of its flags (e.g. --max-num-seqs 32/64/128), run the normal benchmark against each,
// tear the container down, and compare all runs in one report.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const maxSweepVariants = 8 // the comparison report has 8 series colours

var (
	sweepNameRe = regexp.MustCompile(`^[A-Za-z0-9._=-]{1,60}$`)
	ctrNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	kvTokensRe  = regexp.MustCompile(`GPU KV cache size: ([\d,]+) tokens`)
	sweepPoll   = 2 * time.Second // readiness poll interval (tests shorten it)
)

// ---------------------------------------------------------------- config

type SweepServer struct {
	Runtime       string   `json:"runtime"` // podman | docker
	Image         string   `json:"image"`
	Name          string   `json:"name"` // container name
	Port          int      `json:"port"` // host port
	GPUs          string   `json:"gpus"` // "all", "0", ...
	ModelPath     string   `json:"model_path"`
	ModelName     string   `json:"model_name"`
	BaseArgs      []string `json:"base_args"`
	ExtraRunArgs  []string `json:"extra_run_args"`
	ReadyTimeoutS float64  `json:"ready_timeout_s"`
}

type SweepVariant struct {
	Name string   `json:"name"`
	Args []string `json:"args"`
}

type SweepConfig struct {
	Name     string                       `json:"name"`
	Server   SweepServer                  `json:"server"`
	Variants []SweepVariant               `json:"variants"`
	Matrix   map[string][]json.RawMessage `json:"matrix"` // "--flag": [values]; cartesian product
	Bench    json.RawMessage              `json:"bench"`  // normal ibench config; endpoint and model are filled in
}

// parseSweepConfig applies defaults, expands the matrix into variants and validates everything,
// including the benchmark config, before any container is started.
func parseSweepConfig(b []byte) (SweepConfig, error) {
	sc := SweepConfig{Server: SweepServer{Runtime: "podman", Name: "ibench-sweep", Port: 8000, GPUs: "all", ReadyTimeoutS: 600}}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sc); err != nil {
		return sc, fmt.Errorf("sweep JSON: %w", err)
	}
	s := sc.Server
	switch {
	case s.Runtime != "podman" && s.Runtime != "docker":
		return sc, errors.New("server.runtime: podman | docker")
	case s.Image == "":
		return sc, errors.New("server.image gerekli")
	case s.ModelPath == "" || s.ModelName == "":
		return sc, errors.New("server.model_path ve server.model_name gerekli")
	case !ctrNameRe.MatchString(s.Name):
		return sc, fmt.Errorf("server.name geçersiz: %q", s.Name)
	case s.Port < 1 || s.Port > 65535:
		return sc, errors.New("server.port 1-65535 olmalı")
	case s.GPUs == "":
		return sc, errors.New("server.gpus boş olamaz")
	case s.ReadyTimeoutS <= 0 || s.ReadyTimeoutS > 7200:
		return sc, errors.New("server.ready_timeout_s (0,7200] olmalı")
	}
	mv, err := expandMatrix(sc.Matrix)
	if err != nil {
		return sc, err
	}
	sc.Variants = append(sc.Variants, mv...)
	if len(sc.Variants) == 0 {
		return sc, errors.New("en az bir variant ya da matrix gerekli")
	}
	if len(sc.Variants) > maxSweepVariants {
		return sc, fmt.Errorf("en fazla %d variant (karşılaştırma raporu sınırı), %d verildi", maxSweepVariants, len(sc.Variants))
	}
	seen := map[string]bool{}
	for _, v := range sc.Variants {
		if !sweepNameRe.MatchString(v.Name) {
			return sc, fmt.Errorf("variant adı geçersiz (harf, rakam, . _ = - ve en fazla 60 karakter): %q", v.Name)
		}
		if seen[v.Name] {
			return sc, fmt.Errorf("variant adı tekrar ediyor: %q", v.Name)
		}
		seen[v.Name] = true
	}
	if _, err := sc.benchConfig(fmt.Sprintf("http://localhost:%d", s.Port), "x"); err != nil {
		return sc, fmt.Errorf("bench: %w", err)
	}
	return sc, nil
}

// expandMatrix turns {"--max-num-seqs":[32,64], "--max-num-batched-tokens":[4096]} into the cartesian product.
func expandMatrix(m map[string][]json.RawMessage) ([]SweepVariant, error) {
	if len(m) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(m))
	for k, vals := range m {
		if !strings.HasPrefix(k, "--") || len(k) < 3 {
			return nil, fmt.Errorf("matrix anahtarı '--bayrak' biçiminde olmalı: %q", k)
		}
		if len(vals) == 0 {
			return nil, fmt.Errorf("matrix %q için değer yok", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []SweepVariant{{}}
	for _, k := range keys {
		var next []SweepVariant
		for _, base := range out {
			for _, raw := range m[k] {
				val := strings.TrimSpace(string(raw))
				if strings.HasPrefix(val, `"`) {
					if err := json.Unmarshal(raw, &val); err != nil {
						return nil, fmt.Errorf("matrix %q değeri okunamadı: %s", k, raw)
					}
				}
				part := strings.TrimLeft(k, "-") + "=" + val
				name := part
				if base.Name != "" {
					name = base.Name + "_" + part
				}
				next = append(next, SweepVariant{Name: name, Args: append(append([]string{}, base.Args...), k, val)})
			}
		}
		out = next
	}
	for i := range out {
		out[i].Name = regexp.MustCompile(`[^A-Za-z0-9._=-]`).ReplaceAllString(out[i].Name, "_")
	}
	return out, nil
}

// benchConfig builds the per-variant benchmark config: the user's "bench" block with endpoint and model forced.
func (sc SweepConfig) benchConfig(url, name string) (Config, error) {
	m := map[string]any{}
	if len(sc.Bench) > 0 {
		if err := json.Unmarshal(sc.Bench, &m); err != nil {
			return Config{}, fmt.Errorf("JSON nesnesi olmalı: %w", err)
		}
	}
	m["endpoint"] = map[string]any{"type": "url", "url": url, "verify_tls": true}
	m["model"] = sc.Server.ModelName
	m["name"] = name
	b, _ := json.Marshal(m)
	return parseConfig(b)
}

// runArgs is the `<runtime> run ...` argument list for one variant. Variant args come last, so they
// override base_args for flags that appear in both (argparse keeps the last value).
func (s SweepServer) runArgs(v SweepVariant) []string {
	a := []string{"run", "-d", "--name", s.Name}
	if s.Runtime == "docker" {
		a = append(a, "--gpus", s.GPUs)
	} else {
		a = append(a, "--device", "nvidia.com/gpu="+s.GPUs)
	}
	a = append(a, "-p", fmt.Sprintf("%d:8000", s.Port), "-v", s.ModelPath+":/model:ro")
	a = append(a, s.ExtraRunArgs...)
	a = append(a, s.Image, "--model", "/model", "--served-model-name", s.ModelName, "--host", "0.0.0.0", "--port", "8000")
	a = append(a, s.BaseArgs...)
	return append(a, v.Args...)
}

// ---------------------------------------------------------------- container runtime

type containerRuntime interface {
	Start(ctx context.Context, s SweepServer, v SweepVariant) error
	Alive(ctx context.Context, name string) bool
	Logs(ctx context.Context, name string, tail int) string
	Remove(ctx context.Context, name string)
	URL(s SweepServer) string
}

type cliRuntime struct{ bin string }

func (c cliRuntime) run(ctx context.Context, args ...string) (string, error) {
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

func (c cliRuntime) Start(ctx context.Context, s SweepServer, v SweepVariant) error {
	c.Remove(ctx, s.Name) // leftover from a crashed sweep
	if out, err := c.run(ctx, s.runArgs(v)...); err != nil {
		return fmt.Errorf("%s run başarısız: %w: %s", c.bin, err, lastLines(out, 6))
	}
	return nil
}

func (c cliRuntime) Alive(ctx context.Context, name string) bool {
	out, err := c.run(ctx, "inspect", "-f", "{{.State.Running}}", name)
	return err == nil && out == "true"
}

func (c cliRuntime) Logs(ctx context.Context, name string, tail int) string {
	out, _ := c.run(ctx, "logs", "--tail", strconv.Itoa(tail), name)
	return out
}

func (c cliRuntime) Remove(ctx context.Context, name string) { c.run(ctx, "rm", "-f", name) }

func (c cliRuntime) URL(s SweepServer) string { return fmt.Sprintf("http://localhost:%d", s.Port) }

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// ---------------------------------------------------------------- sweep

type SweepResult struct {
	Variant  SweepVariant `json:"variant"`
	Status   string       `json:"status"` // done | failed | stopped
	Error    string       `json:"error,omitempty"`
	RunFile  string       `json:"run_file,omitempty"`
	StartupS float64      `json:"startup_s,omitempty"`
	KVTokens *int         `json:"kv_cache_tokens,omitempty"`
	Capacity
}

// Capacity is the headline of one run in a summary.json: SLO capacity and peak throughput.
type Capacity struct {
	RecLevel       *float64 `json:"recommended_level,omitempty"`
	RecOutTokPerS  *float64 `json:"recommended_out_tok_per_s,omitempty"`
	RecTTFTp95     *float64 `json:"recommended_ttft_p95_ms,omitempty"`
	RecTPOTp95     *float64 `json:"recommended_tpot_p95_ms,omitempty"`
	PeakOutTokPerS *float64 `json:"peak_out_tok_per_s,omitempty"`
}

func capacityOf(r *Run) (c Capacity) {
	if rec := recommend(r); rec != nil {
		c.RecLevel, c.RecOutTokPerS = pf(rec.Level), pf(rec.OutTokPerS)
		c.RecTTFTp95 = pf(rec.TTFT.P95)
		if rec.TPOT != nil {
			c.RecTPOTp95 = pf(rec.TPOT.P95)
		}
	}
	for _, s := range r.Stages {
		if c.PeakOutTokPerS == nil || s.OutTokPerS > *c.PeakOutTokPerS {
			c.PeakOutTokPerS = pf(s.OutTokPerS)
		}
	}
	return c
}

type SweepSummary struct {
	Name    string        `json:"name"`
	Created string        `json:"created"`
	Server  SweepServer   `json:"server"`
	Results []SweepResult `json:"results"`
	Best    string        `json:"best,omitempty"` // variant with the highest SLO-compliant load, ties by throughput
}

func waitReady(ctx context.Context, rt containerRuntime, s SweepServer, url string) error {
	deadline := time.Now().Add(time.Duration(s.ReadyTimeoutS * float64(time.Second)))
	hc := &http.Client{Timeout: 3 * time.Second}
	for {
		if !rt.Alive(ctx, s.Name) {
			return fmt.Errorf("konteyner çıktı: %s", lastLines(rt.Logs(context.WithoutCancel(ctx), s.Name, 15), 6))
		}
		req, _ := http.NewRequestWithContext(ctx, "GET", url+"/v1/models", nil)
		if resp, err := hc.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("sunucu %.0f sn içinde hazır olmadı", s.ReadyTimeoutS)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sweepPoll):
		}
	}
}

func pf(v float64) *float64 { return &v }

// runSweep runs every variant in order. A variant that fails to start or benchmark is recorded and the sweep continues.
func runSweep(ctx context.Context, sc SweepConfig, rt containerRuntime, outDir, dataDir string, logf func(string, ...any)) (*SweepSummary, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	sum := &SweepSummary{Name: sc.Name, Created: nowISO(), Server: sc.Server}
	var runFiles []string
	cleanup := func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		rt.Remove(c, sc.Server.Name)
	}
	defer cleanup()

	for i, v := range sc.Variants {
		if ctx.Err() != nil {
			break
		}
		res := SweepResult{Variant: v, Status: "failed"}
		logf("variant %d/%d: %s  %s", i+1, len(sc.Variants), v.Name, strings.Join(v.Args, " "))
		t0 := time.Now()
		err := rt.Start(ctx, sc.Server, v)
		if err == nil {
			err = waitReady(ctx, rt, sc.Server, rt.URL(sc.Server))
		}
		res.StartupS = round(time.Since(t0).Seconds(), 1)
		if err != nil {
			res.Error = err.Error()
			if ctx.Err() != nil {
				res.Status = "stopped"
			}
			logf("  başarısız: %s", res.Error)
			cleanup()
			sum.Results = append(sum.Results, res)
			continue
		}
		if m := kvTokensRe.FindStringSubmatch(rt.Logs(ctx, sc.Server.Name, 2000)); m != nil {
			if n, err := strconv.Atoi(strings.ReplaceAll(m[1], ",", "")); err == nil {
				res.KVTokens = &n
			}
		}
		logf("  hazır (%.0f sn), benchmark başlıyor", res.StartupS)

		cfg, err := sc.benchConfig(rt.URL(sc.Server), v.Name)
		if err != nil {
			res.Error = err.Error()
			cleanup()
			sum.Results = append(sum.Results, res)
			continue
		}
		file := filepath.Join(outDir, v.Name+".json")
		rn := NewRunner(newRunID(), cfg, dataDir, saveRun(file))
		rn.Run(ctx)
		r := rn.run
		res.Status, res.RunFile = r.Status, filepath.Base(file)
		if r.Error != nil {
			res.Error = *r.Error
		}
		res.Capacity = capacityOf(r)
		if r.Status == "done" {
			runFiles = append(runFiles, file)
		}
		cleanup() // free the GPU before the next variant starts
		sum.Results = append(sum.Results, res)
	}

	sum.Best = bestVariant(sum.Results)
	if err := writeJSONFile(filepath.Join(outDir, "summary.json"), sum); err != nil {
		return sum, err
	}
	if len(runFiles) > 0 {
		var runs [][]byte
		for _, f := range runFiles {
			b, err := os.ReadFile(f)
			if err != nil {
				return sum, err
			}
			runs = append(runs, b)
		}
		if err := os.WriteFile(filepath.Join(outDir, "comparison.html"), renderReport(runs), 0o644); err != nil {
			return sum, err
		}
	}
	return sum, ctx.Err()
}

// bestVariant: highest SLO-compliant load level, ties broken by throughput at that level.
func bestVariant(rs []SweepResult) string {
	best := -1
	for i, r := range rs {
		if r.Status != "done" || r.RecLevel == nil {
			continue
		}
		if best < 0 || *r.RecLevel > *rs[best].RecLevel ||
			(*r.RecLevel == *rs[best].RecLevel && *r.RecOutTokPerS > *rs[best].RecOutTokPerS) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return rs[best].Variant.Name
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func printSweep(w io.Writer, sum *SweepSummary) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "variant\tdurum\tbaşlangıç sn\tKV token\tSLO içi seviye\tçıkış tok/s\tTTFT p95\tTPOT p95\ttepe tok/s\t")
	for _, r := range sum.Results {
		kv := "-"
		if r.KVTokens != nil {
			kv = strconv.Itoa(*r.KVTokens)
		}
		mark := ""
		if r.Variant.Name == sum.Best {
			mark = " ← öneri"
		}
		fmt.Fprintf(tw, "%s\t%s\t%.0f\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Variant.Name, r.Status, r.StartupS, kv,
			num(r.RecLevel, "%g"), num(r.RecOutTokPerS, "%.0f"), num(r.RecTTFTp95, "%.0f"), num(r.RecTPOTp95, "%.1f"), num(r.PeakOutTokPerS, "%.0f"), mark)
	}
	tw.Flush()
}

// num formats an optional number for the stdout tables; "-" when missing.
func num(p *float64, f string) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf(f, *p)
}
