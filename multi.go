package main

// Multi-target runs: one config file with "targets" measures several endpoints/models, one after
// another or all at the same time. Each target becomes a normal run; the shared settings are written once.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"text/tabwriter"
)

// RunGroup is stored in every run of a multi-target config.
type RunGroup struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Parallel bool     `json:"parallel"`        // the targets ran at the same time
	Targets  []string `json:"targets"`         // names of all targets in the group
	Sweep    string   `json:"sweep,omitempty"` // "input_tokens": the targets came from dataset.input_tokens_sweep
	// Comparisons: the named comparisons of the config (comparisons.go); the server links one report per entry.
	Comparisons []Comparison `json:"comparisons,omitempty"`
	// SamePrompts: this run got the group's prompt texts (same_prompts, seed PromptSeed); false when the
	// group opted out or the target set its own seed.
	SamePrompts bool  `json:"same_prompts"`
	PromptSeed  int64 `json:"prompt_seed,omitempty"`
}

// promptShare is the prompt content of a group with same_prompts: one seed, and the word counts from the
// calibration of the first sharing target (owner), so every target sends the same texts.
type promptShare struct {
	seed  int64
	owner int
	once  sync.Once
	ready chan struct{}
	cal   *Calibration
}

func (s *promptShare) publish(c *Calibration) { s.once.Do(func() { s.cal = c; close(s.ready) }) }

type MultiConfig struct {
	Name        string
	Parallel    bool
	Targets     []Config     // each is the shared config with the target's fields on top
	Slugs       []string     // unique, file-safe target names (<slug>.json)
	Sweep       string       // "input_tokens" for dataset.input_tokens_sweep (inputsweep.go)
	Comparisons []Comparison // "comparisons" (comparisons.go)
	SamePrompts bool         // "same_prompts" (default true): every target gets the same prompt texts
	Seed        int64        // the shared seed; 0 = drawn for the group
}

// targetKeys are the fields a target may set; everything else is shared.
var targetKeys = map[string]bool{"name": true, "endpoint": true, "model": true, "models": true, "slo": true, "dataset": true, "load": true, "ignore_eos": true, "extra_body": true, "seed": true}

var slugRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// trASCII keeps Turkish names readable in file names ("giriş 1024" → giris-1024, not giri-1024).
var trASCII = strings.NewReplacer("ç", "c", "Ç", "C", "ğ", "g", "Ğ", "G", "ı", "i", "İ", "I", "ö", "o", "Ö", "O", "ş", "s", "Ş", "S", "ü", "u", "Ü", "U")

// parseMulti reads a config with "targets". ok is false when the config has no "targets" key (a normal config).
// Every target is the shared config deep-merged with the target object, parsed by parseConfig,
// so defaults and validation are the same as for a single run.
func parseMulti(b []byte) (mc MultiConfig, ok bool, err error) {
	var shared map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber() // keep large integers (seed) exact through the merge
	if d.Decode(&shared) != nil {
		return mc, false, nil // parseConfig reports the JSON error
	}
	sweep, err := inputSweepTargets(shared)
	if err != nil {
		return mc, true, err
	}
	raw, ok := shared["targets"]
	if sweep != nil {
		raw, ok, mc.Sweep = sweep, true, "input_tokens"
	}
	rawCmp, hasCmp := shared["comparisons"]
	delete(shared, "comparisons")
	if !ok {
		if hasCmp {
			return mc, true, fmt.Errorf("comparisons yalnız targets (veya dataset.input_tokens_sweep) olan config'de kullanılır")
		}
		return mc, false, nil
	}
	targets, _ := raw.([]any)
	if len(targets) == 0 || len(targets) > maxReportRuns {
		return mc, true, fmt.Errorf("targets 1–%d hedef olmalı (karşılaştırma raporu sınırı), %d verildi", maxReportRuns, len(targets))
	}
	if p, has := shared["parallel"]; has {
		if mc.Parallel, ok = p.(bool); !ok {
			return mc, true, fmt.Errorf("parallel true ya da false olmalı")
		}
	}
	mc.SamePrompts = true
	if p, has := shared["same_prompts"]; has {
		if mc.SamePrompts, ok = p.(bool); !ok {
			return mc, true, fmt.Errorf("same_prompts true ya da false olmalı")
		}
	}
	if n, isNum := shared["seed"].(json.Number); isNum {
		mc.Seed, _ = n.Int64() // a bad value fails in parseConfig below
	}
	delete(shared, "targets")
	delete(shared, "parallel")
	delete(shared, "same_prompts")
	mc.Name, _ = shared["name"].(string)
	names, slugs := map[string]bool{}, map[string]bool{"summary": true, "comparison": true}
	for i, t := range targets {
		tm, isObj := t.(map[string]any)
		if !isObj {
			return mc, true, fmt.Errorf("targets[%d]: JSON nesnesi olmalı", i)
		}
		for k := range tm {
			if !targetKeys[k] {
				return mc, true, fmt.Errorf("targets[%d]: bilinmeyen alan %q (hedefte yazılabilir: name, endpoint, model, models, slo, dataset, load, ignore_eos, extra_body, seed)", i, k)
			}
		}
		if _, has := tm["endpoint"]; !has {
			return mc, true, fmt.Errorf("targets[%d]: endpoint gerekli", i)
		}
		m := mergeJSON(shared, tm)
		if tl, _ := tm["load"].(map[string]any); tl != nil { // the target's levels or search replaces the shared one
			ml := m["load"].(map[string]any)
			if _, has := tl["search"]; has && tl["levels"] == nil {
				delete(ml, "levels")
			}
			if _, has := tl["levels"]; has && tl["search"] == nil {
				delete(ml, "search")
			}
		}
		if _, has := tm["models"]; has && tm["model"] == nil { // the target's model or models replaces the shared one
			delete(m, "model")
		}
		if _, has := tm["model"]; has && tm["models"] == nil {
			delete(m, "models")
		}
		if _, has := tm["name"]; !has {
			m["name"] = fmt.Sprintf("hedef-%d", i+1)
		}
		cb, _ := json.Marshal(m)
		cfg, err := parseConfig(cb)
		if err != nil {
			return mc, true, fmt.Errorf("targets[%d] (%s): %w", i, cfg.Name, err)
		}
		if names[cfg.Name] {
			return mc, true, fmt.Errorf("targets[%d]: hedef adı tekrar ediyor: %q", i, cfg.Name)
		}
		names[cfg.Name] = true
		mc.Targets, mc.Slugs = append(mc.Targets, cfg), append(mc.Slugs, fileSlug(cfg.Name, "hedef", slugs))
	}
	if hasCmp {
		if mc.Comparisons, err = parseComparisons(rawCmp, mc.Targets); err != nil {
			return mc, true, err
		}
	}
	if mc.Parallel {
		total := 0.0
		for _, c := range mc.Targets {
			total += maxInflight(c.Load)
		}
		if total > maxParallelInflight {
			return mc, true, fmt.Errorf("aynı anda koşan hedeflerin toplam en yüksek eşzamanlılığı %g; en fazla %d olabilir (seviyeleri veya max_concurrency'yi düşürün)", total, maxParallelInflight)
		}
	}
	return mc, true, nil
}

// fileSlug makes a file-safe name (Turkish letters transliterated, at most 60 bytes) that is not in taken
// (case-insensitive) and adds it to taken.
func fileSlug(name, fallback string, taken map[string]bool) string {
	slug := strings.Trim(slugRe.ReplaceAllString(trASCII.Replace(name), "-"), "-.")
	slug = slug[:min(len(slug), 60)]
	if slug == "" {
		slug = fallback
	}
	for base, n := slug, 2; taken[strings.ToLower(slug)]; n++ {
		slug = fmt.Sprintf("%s-%d", base, n)
	}
	taken[strings.ToLower(slug)] = true
	return slug
}

// mergeJSON returns base with over on top: objects are merged key by key, any other value replaces.
// base is not changed.
func mergeJSON(base, over map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(over))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		bm, ok1 := out[k].(map[string]any)
		om, ok2 := v.(map[string]any)
		if ok1 && ok2 {
			v = mergeJSON(bm, om)
		}
		out[k] = v
	}
	return out
}

const parallelWarning = "Bu test %d hedefle aynı anda koştu: istemcinin CPU'su ve ağı paylaşıldı. Sonuçlar hedeflerin birbirine etkisini de içerir."

// groupRunners makes one Runner per target (mk gives the id and save function) and marks each with the group.
// In sequential mode every target but the first waits as "queued". With same_prompts every target that
// keeps the shared seed gets the group's prompt texts (promptShare).
func groupRunners(mc MultiConfig, gid string, mk func(i int, cfg Config) *Runner) []*Runner {
	g := RunGroup{ID: gid, Name: mc.Name, Parallel: mc.Parallel, Sweep: mc.Sweep, Comparisons: mc.Comparisons}
	for _, c := range mc.Targets {
		g.Targets = append(g.Targets, c.Name)
	}
	var share *promptShare
	if mc.SamePrompts {
		share = &promptShare{seed: mc.Seed, owner: -1, ready: make(chan struct{})}
		if share.seed == 0 {
			share.seed = rand.Int63n(1<<53-1) + 1 // exact in the report (a JS number)
		}
	}
	rns := make([]*Runner, len(mc.Targets))
	for i, cfg := range mc.Targets {
		rn := mk(i, cfg)
		rg := g
		rn.idx = i
		if share != nil && cfg.Seed == mc.Seed { // a target with its own seed gets its own prompts
			if share.owner < 0 {
				share.owner = i
			}
			rn.share, rg.SamePrompts, rg.PromptSeed = share, true, share.seed
		}
		rn.run.Group = &rg
		switch {
		case mc.Parallel:
			rn.warn(fmt.Sprintf(parallelWarning, len(mc.Targets)))
		case i > 0:
			rn.run.Status = "queued"
		}
		rns[i] = rn
	}
	return rns
}

// runGroup runs the runners all at once (parallel) or one after another. When ctx ends, the targets
// that have not started are saved as "stopped".
func runGroup(ctx context.Context, rns []*Runner, parallel bool) {
	if parallel {
		var wg sync.WaitGroup
		for _, rn := range rns {
			wg.Add(1)
			go func() { defer wg.Done(); rn.Run(ctx) }()
		}
		wg.Wait()
		return
	}
	for _, rn := range rns {
		if ctx.Err() != nil {
			rn.run.update(func() { rn.run.Status, rn.run.Finished = "stopped", ptr(nowISO()) })
			rn.save(rn.run)
			continue
		}
		rn.run.update(func() { rn.run.Status = "running" })
		rn.Run(ctx)
	}
}

// ---------------------------------------------------------------- summary.json

type TargetResult struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // done | failed | stopped | skipped (input sweep: does not fit max_model_len)
	Error   string `json:"error,omitempty"`
	RunFile string `json:"run_file"`
	Model   string `json:"model,omitempty"`
	Errors  int    `json:"errors"` // failed requests over all load levels
	Capacity
	InputTokens int `json:"input_tokens,omitempty"` // input sweep only
}

type GroupSummary struct {
	ID          string             `json:"id"`
	Name        string             `json:"name"`
	Parallel    bool               `json:"parallel"`
	Created     string             `json:"created"`
	Targets     []TargetResult     `json:"targets"`
	Sweep       string             `json:"sweep,omitempty"`
	Comparisons []ComparisonResult `json:"comparisons,omitempty"` // comparisons.go
}

func targetResult(r *Run, file string) TargetResult {
	t := TargetResult{Name: r.Name, Status: r.Status, RunFile: file, Model: r.Config.Model, Capacity: capacityOf(r)}
	if r.Error != nil {
		t.Error = *r.Error
	}
	if r.Resolved != nil {
		t.Model = r.Resolved.Model
	}
	for _, s := range r.Stages {
		t.Errors += s.Errors
	}
	if r.Group != nil && r.Group.Sweep == "input_tokens" {
		t.InputTokens = r.Config.Dataset.InputTokens
	}
	return t
}

func printTargets(w io.Writer, sum GroupSummary) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "hedef\tdurum\tmodel\tSLO içi seviye\tçıkış tok/s\tTTFT p95\tTPOT p95\ttepe tok/s\thata\t")
	for _, r := range sum.Targets {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t\n", r.Name, r.Status, r.Model, num(r.RecLevel, "%g"),
			num(r.RecOutTokPerS, "%.0f"), num(r.RecTTFTp95, "%.0f"), num(r.RecTPOTp95, "%.1f"), num(r.PeakOutTokPerS, "%.0f"), r.Errors)
	}
	tw.Flush()
}

// maxParallelInflight: the same limit as one run's max_concurrency, for all targets of a parallel group together.
const maxParallelInflight = 4096

// maxInflight is the most requests one target can have open: its highest level in concurrency mode,
// max_concurrency in rate mode.
func maxInflight(l LoadCfg) float64 {
	if l.Mode != "concurrency" {
		return float64(l.MaxConcurrency)
	}
	m := 0.0
	for _, v := range l.Levels {
		m = max(m, v)
	}
	if l.Search != nil {
		m = max(m, l.Search.Max)
	}
	return m
}
