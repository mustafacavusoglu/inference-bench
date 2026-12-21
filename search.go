package main

// load.search: instead of a fixed levels list, find the highest load level that meets the SLO.

import (
	"fmt"
	"io"
	"math"
	"strconv"
)

type SearchCfg struct {
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
	MaxSteps int     `json:"max_steps"` // measured stages of the search, without the confirm stage
	Confirm  bool    `json:"confirm"`   // measure the found level once more with 2× the requests
}

type SearchProbe struct {
	Level   float64 `json:"level"`
	Pass    bool    `json:"pass"`
	Confirm bool    `json:"confirm,omitempty"`
}

type SearchResult struct {
	FoundLevel *float64      `json:"found_level"` // null: even min did not meet the SLO
	Probes     []SearchProbe `json:"probes"`      // in run order, one per stage
	Confirmed  bool          `json:"confirmed"`   // the confirm stage passed too
}

// searchLevels grows the level ×2 from min until probe fails or max is reached, then bisects between the
// last passing and the first failing level until the gap is ≤ 10% (concurrency: no integer between them)
// or max_steps probes ran. Concurrency levels are integers; rate levels have 2 significant digits.
// With confirm the found level runs once more; if that fails, the next lower passing level is the result.
func searchLevels(c SearchCfg, conc bool, probe func(level float64, confirm bool) (bool, error)) (*SearchResult, error) {
	res := &SearchResult{Probes: []SearchProbe{}}
	try := func(level float64, confirm bool) (bool, error) {
		ok, err := probe(level, confirm)
		if err == nil {
			res.Probes = append(res.Probes, SearchProbe{level, ok, confirm})
		}
		return ok, err
	}
	snap := func(x float64) float64 {
		if conc {
			return math.Max(1, math.Round(x))
		}
		v, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'g', 2, 64), 64)
		return v
	}
	lo, hi := c.Min, c.Max
	if conc {
		lo, hi = snap(lo), snap(hi)
	}
	var good, bad float64 // 0 = none yet
	level := lo
	for step := 0; step < c.MaxSteps; step++ {
		ok, err := try(level, false)
		if err != nil {
			return res, err
		}
		if ok {
			good = level
		} else {
			bad = level
		}
		switch {
		case bad == 0 && level >= hi: // max meets the SLO
		case bad == 0:
			level = math.Min(snap(level*2), hi)
			continue
		case good == 0: // even min fails
		default:
			next := snap((good + bad) / 2)
			if next > good && next < bad && bad-good > 0.1*good {
				level = next
				continue
			}
		}
		break
	}
	if good > 0 {
		res.FoundLevel = ptr(good)
	}
	if c.Confirm && good > 0 {
		ok, err := try(good, true)
		if err != nil {
			return res, err
		}
		if res.Confirmed = ok; !ok {
			res.FoundLevel = nil // one step down: the highest other level that passed
			for _, p := range res.Probes {
				if p.Pass && p.Level < good && (res.FoundLevel == nil || p.Level > *res.FoundLevel) {
					res.FoundLevel = ptr(p.Level)
				}
			}
		}
	}
	return res, nil
}

// printSearch writes the search result under the stage table of "ibench run".
func printSearch(w io.Writer, r *Run) {
	sr := r.Search
	if sr == nil {
		return
	}
	n, conf := len(sr.Probes), ""
	if n > 0 && sr.Probes[n-1].Confirm {
		conf = " · doğrulama: SLO yine karşılandı"
		if !sr.Confirmed {
			conf = " · doğrulama başarısız, bir adım aşağı inildi"
		}
	}
	if sr.FoundLevel == nil {
		fmt.Fprintf(w, "otomatik arama: %d denemede SLO içinde seviye bulunamadı%s\n", n, conf)
		return
	}
	fmt.Fprintf(w, "otomatik arama: SLO içindeki en yüksek seviye %g, %d denemede bulundu%s\n", *sr.FoundLevel, n, conf)
}
