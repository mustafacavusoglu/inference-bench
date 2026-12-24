package main

// Named comparisons of a multi-target config ("comparisons"): after all targets finish, the CLI writes one
// report per comparison (compare-<slug>.html) with the chosen targets and old run files, and can gate each
// member against a baseline member (exit 3). The server stores the comparisons on the group and serves
// their reports at GET /api/groups/{gid}/compare/{i}; it never reads files and has no baseline gate.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Comparison struct {
	Name     string   `json:"name"`
	Targets  []string `json:"targets"`
	Files    []string `json:"files,omitempty"` // run files (CLI only), relative to the config file's directory
	Metrics  []string `json:"metrics,omitempty"`
	Sections []string `json:"sections,omitempty"`
	Plan     *PlanCfg `json:"plan,omitempty"`
	Baseline string   `json:"baseline,omitempty"` // a member (target name or one of Files): regression gate, CLI only
	MaxDrop  *float64 `json:"max_drop,omitempty"` // % (default 10 with a baseline)

	fileRuns [][]byte // run JSON of Files, read by loadComparisonFiles
}

const maxComparisons = 16

// parseComparisons decodes "comparisons" of a multi-target config and checks it against the targets.
// It reads no file, so the server can use it too.
func parseComparisons(raw any, targets []Config) ([]Comparison, error) {
	list, _ := raw.([]any)
	if len(list) == 0 || len(list) > maxComparisons {
		return nil, fmt.Errorf("comparisons 1–%d karşılaştırmalık bir liste olmalı", maxComparisons)
	}
	var names []string
	for _, t := range targets {
		names = append(names, t.Name)
	}
	cs := make([]Comparison, len(list))
	for i, v := range list {
		b, _ := json.Marshal(v)
		d := json.NewDecoder(bytes.NewReader(b))
		d.DisallowUnknownFields()
		if err := d.Decode(&cs[i]); err != nil {
			return nil, fmt.Errorf("comparisons[%d]: %v (yazılabilir: name, targets, files, metrics, sections, plan, baseline, max_drop)", i, err)
		}
	}
	return cs, validateComparisons(cs, names)
}

func validateComparisons(cs []Comparison, names []string) error {
	seen := map[string]bool{}
	for i := range cs {
		c := &cs[i]
		label := fmt.Sprintf("comparisons[%d] (%q)", i, c.Name)
		switch {
		case strings.TrimSpace(c.Name) == "":
			return fmt.Errorf("comparisons[%d]: name gerekli", i)
		case utf8.RuneCountInString(c.Name) > 100:
			return fmt.Errorf("%s: name en fazla 100 karakter", label)
		case seen[c.Name]:
			return fmt.Errorf("%s: karşılaştırma adı tekrar ediyor", label)
		}
		seen[c.Name] = true
		members := map[string]bool{}
		for _, m := range slices.Concat(c.Targets, c.Files) {
			if members[m] {
				return fmt.Errorf("%s: üye iki kez yazılmış: %q", label, m)
			}
			members[m] = true
		}
		for _, t := range c.Targets {
			if !slices.Contains(names, t) {
				return fmt.Errorf("%s: bilinmeyen hedef %q (hedefler: %s)", label, t, strings.Join(names, ", "))
			}
		}
		if slices.Contains(c.Files, "") {
			return fmt.Errorf("%s: files içinde dosya adı boş", label)
		}
		if n := len(members); n < 2 || n > maxReportRuns {
			return fmt.Errorf("%s: en az 2, en fazla %d üye (targets + files) olmalı, %d verildi", label, maxReportRuns, n)
		}
		// metrics, sections and plan follow the rules of report.json: check them with placeholder runs
		sp := reportSpec{Title: c.Name, Metrics: c.Metrics, Sections: c.Sections, Plan: c.Plan}
		for range members {
			sp.Runs = append(sp.Runs, specRun{File: "-"})
		}
		if _, _, err := buildReportView(sp, label, func(string) ([]byte, error) { return []byte("null"), nil }); err != nil {
			return err
		}
		if c.MaxDrop != nil {
			if c.Baseline == "" {
				return fmt.Errorf("%s: max_drop yalnız baseline ile kullanılır", label)
			}
			if !(*c.MaxDrop >= 0) { // also refuses NaN
				return fmt.Errorf("%s: max_drop 0 veya pozitif bir sayı olmalı", label)
			}
		}
		if c.Baseline != "" {
			if !members[c.Baseline] {
				return fmt.Errorf("%s: baseline %q bu karşılaştırmanın üyesi değil (targets ya da files içinde olmalı)", label, c.Baseline)
			}
			if c.MaxDrop == nil {
				c.MaxDrop = ptr(10.0)
			}
		}
	}
	return nil
}

// refuseComparisonFiles: the server never reads a path a user gives, so files (and file baselines) are CLI only.
func refuseComparisonFiles(cs []Comparison) error {
	for i, c := range cs {
		if len(c.Files) > 0 {
			return fmt.Errorf("comparisons[%d] (%q): files yalnız komut satırında (ibench run) kullanılır; sunucu dosya yolu okumaz", i, c.Name)
		}
	}
	return nil
}

// memberLabel is the name of a member in the report and the gate table: the target name, or the file name without .json.
func memberLabel(c Comparison, m string) string {
	if slices.Contains(c.Files, m) {
		return strings.TrimSuffix(filepath.Base(m), ".json")
	}
	return m
}

// loadComparisonFiles reads the run files of every comparison (relative to dir) before any benchmark starts,
// and checks that a baseline can be compared with every other member (same API type and load mode).
func loadComparisonFiles(cs []Comparison, dir string, targets []Config) error {
	for i := range cs {
		c := &cs[i]
		label := fmt.Sprintf("comparisons[%d] (%q)", i, c.Name)
		cfgs, old := map[string]Config{}, map[string]bool{}
		for _, t := range targets {
			if slices.Contains(c.Targets, t.Name) {
				cfgs[t.Name] = t
			}
		}
		c.fileRuns = nil
		for _, f := range c.Files {
			p := f
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			b, err := loadRunFile(p)
			if err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
			var r Run
			json.Unmarshal(b, &r)
			cfgs[f], old[f] = r.Config, oldRates(&r)
			c.fileRuns = append(c.fileRuns, b)
		}
		if c.Baseline == "" {
			continue
		}
		base := cfgs[c.Baseline]
		for m, cfg := range cfgs {
			if cfg.apiKind() != base.apiKind() || cfg.Load.Mode != base.Load.Mode {
				return fmt.Errorf("%s: %q ile baseline %q karşılaştırılamaz: API türü veya yük modu farklı (%s/%s, %s/%s)",
					label, m, c.Baseline, cfg.apiKind(), cfg.Load.Mode, base.apiKind(), base.Load.Mode)
			}
			if base.itemsAPI() && old[m] != old[c.Baseline] {
				return fmt.Errorf("%s: %q ile baseline %q karşılaştırılamaz: %s", label, m, c.Baseline, oldRatesReason)
			}
		}
	}
	return nil
}

type ComparisonGate struct {
	Baseline string   `json:"baseline"`
	MaxDrop  float64  `json:"max_drop"`
	Failed   []string `json:"failed"`         // members whose SLO capacity or tok/s at SLO fell more than max_drop %
	Note     string   `json:"note,omitempty"` // why the gate was not checked
}

type ComparisonResult struct {
	Name    string          `json:"name"`
	File    string          `json:"file,omitempty"` // compare-<slug>.html; empty when the comparison was skipped
	Members []string        `json:"members"`
	Skipped []string        `json:"skipped,omitempty"` // targets left out: they did not finish "done"
	Note    string          `json:"note,omitempty"`
	Gate    *ComparisonGate `json:"gate,omitempty"`
}

// runComparisons writes compare-<slug>.html into dir for every comparison and runs the baseline gates
// (tables on w). done holds the run JSON of every target that finished "done", by target name.
func runComparisons(w io.Writer, dir string, cs []Comparison, done map[string][]byte) (res []ComparisonResult, gateFailed bool, err error) {
	taken := map[string]bool{}
	for _, c := range cs {
		file := "compare-" + fileSlug(c.Name, "karsilastirma", taken) + ".html" // before a skip: names stay stable
		cr := ComparisonResult{Name: c.Name, Members: []string{}}
		runs := map[string][]byte{}
		sp := reportSpec{Title: c.Name, Metrics: c.Metrics, Sections: c.Sections, Plan: c.Plan, Baseline: c.Baseline}
		for _, t := range c.Targets {
			if b, ok := done[t]; ok {
				runs[t] = b
				cr.Members = append(cr.Members, t)
				sp.Runs = append(sp.Runs, specRun{File: t})
			} else {
				cr.Skipped = append(cr.Skipped, t)
			}
		}
		for j, f := range c.Files {
			runs[f] = c.fileRuns[j]
			cr.Members = append(cr.Members, f)
			sp.Runs = append(sp.Runs, specRun{File: f, Name: memberLabel(c, f)})
		}
		if len(cr.Skipped) > 0 {
			log.Printf("karşılaştırma %q: tamamlanmayan hedefler dışarıda bırakıldı: %s", c.Name, strings.Join(cr.Skipped, ", "))
		}
		if len(cr.Members) < 2 {
			cr.Note = "tamamlanan üye 2'den az, karşılaştırma atlandı"
			log.Printf("karşılaştırma %q: %s", c.Name, cr.Note)
			res = append(res, cr)
			continue
		}
		rs, view, e := buildReportView(sp, c.Name, func(k string) ([]byte, error) { return runs[k], nil })
		if e == nil {
			e = os.WriteFile(filepath.Join(dir, file), renderReportView(rs, view), 0o644)
		}
		if e != nil {
			log.Printf("karşılaştırma %q yazılamadı: %v", c.Name, e)
			err = e
		} else {
			cr.File = file
		}
		if c.Baseline != "" {
			cr.Gate = gateComparison(w, c, runs, cr.Members)
			// an unchecked gate (baseline not done, e.g. skipped in an input sweep) must not pass a CI run
			gateFailed = gateFailed || len(cr.Gate.Failed) > 0 || cr.Gate.Note != ""
		}
		res = append(res, cr)
	}
	return res, gateFailed, err
}

// gateComparison compares every member with the baseline (compareRuns, as "ibench compare -max-drop").
func gateComparison(w io.Writer, c Comparison, runs map[string][]byte, members []string) *ComparisonGate {
	g := &ComparisonGate{Baseline: c.Baseline, MaxDrop: *c.MaxDrop, Failed: []string{}}
	if !slices.Contains(members, c.Baseline) {
		g.Note = "baseline tamamlanmadı, eşik kontrol edilemedi (gerileme kontrolü başarısız sayıldı)"
		log.Printf("karşılaştırma %q: %s", c.Name, g.Note)
		return g
	}
	fmt.Fprintf(w, "\nKarşılaştırma: %s (baseline %s, izin verilen düşüş %%%g)\n", termSafe(c.Name), termSafe(memberLabel(c, c.Baseline)), g.MaxDrop)
	var base Run
	json.Unmarshal(runs[c.Baseline], &base)
	base.Name = memberLabel(c, c.Baseline)
	for _, m := range members {
		if m == c.Baseline {
			continue
		}
		var cur Run
		json.Unmarshal(runs[m], &cur)
		cur.Name = memberLabel(c, m)
		fmt.Fprintln(w)
		if compareRuns(w, &base, &cur, g.MaxDrop) {
			g.Failed = append(g.Failed, m)
		}
	}
	return g
}

// printComparisons is the short list at the end of a multi-target run.
func printComparisons(w io.Writer, res []ComparisonResult) {
	fmt.Fprintln(w, "\nKarşılaştırmalar:")
	for _, cr := range res {
		switch {
		case cr.File == "":
			fmt.Fprintf(w, "  %s: atlandı (%s)\n", termSafe(cr.Name), cr.Note)
		case cr.Gate != nil && len(cr.Gate.Failed) > 0:
			fmt.Fprintf(w, "  %s  %s, %d üye, EŞİK AŞILDI: %s\n", cr.File, termSafe(cr.Name), len(cr.Members), termSafe(strings.Join(cr.Gate.Failed, ", ")))
		default:
			fmt.Fprintf(w, "  %s  %s, %d üye\n", cr.File, termSafe(cr.Name), len(cr.Members))
		}
	}
}

// groupCompare: GET /api/groups/{gid}/compare/{i} is the report of comparison i of a group, made from the
// group's runs that finished "done" (read access as /api/compare).
func (s *server) groupCompare(w http.ResponseWriter, r *http.Request) {
	gid := r.PathValue("gid")
	i, err := strconv.Atoi(r.PathValue("i"))
	var g *RunGroup
	ids := map[string]string{} // target name → run id of a done member
	for _, it := range s.listItems() {
		if it.Group != nil && it.Group.ID == gid {
			g = it.Group
			if it.Status == "done" {
				ids[it.Name] = it.ID
			}
		}
	}
	if g == nil || err != nil || i < 0 || i >= len(g.Comparisons) {
		fail(w, 404, "karşılaştırma bulunamadı")
		return
	}
	c := g.Comparisons[i]
	sp := reportSpec{Title: c.Name, Metrics: c.Metrics, Sections: c.Sections, Plan: c.Plan, Baseline: ids[c.Baseline]}
	for _, t := range c.Targets {
		if id, ok := ids[t]; ok {
			sp.Runs = append(sp.Runs, specRun{File: id})
		}
	}
	if len(sp.Runs) < 2 {
		fail(w, 409, "Bu karşılaştırma için en az 2 tamamlanmış hedef gerekli")
		return
	}
	runs, view, err := buildReportView(sp, "karşılaştırma", func(id string) ([]byte, error) {
		run, err := s.load(id)
		if err != nil {
			return nil, err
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
