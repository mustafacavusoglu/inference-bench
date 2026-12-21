package main

// Capacity planning: from the SLO capacity of a run (one replica) to replicas, GPUs and cost for a target load.
// The same maths is in web/report.html (planSection); keep both in step.

import (
	"errors"
	"fmt"
	"io"
	"math"
	"text/tabwriter"
)

// PlanCfg is "plan" in a run config and in a report file. All fields are optional.
type PlanCfg struct {
	TargetUsers    float64 `json:"target_users,omitempty"`     // concurrent users to serve (concurrency mode)
	TargetRPS      float64 `json:"target_rps,omitempty"`       // requests per second to serve (rate mode)
	GPUsPerReplica int     `json:"gpus_per_replica,omitempty"` // default: config.gpus, then resolved.gpus, then 1
	GPUHourCost    float64 `json:"gpu_hour_cost,omitempty"`
	Currency       string  `json:"currency,omitempty"`
}

func validatePlanCfg(p *PlanCfg) error {
	if p == nil {
		return nil
	}
	if p.TargetUsers < 0 || p.TargetRPS < 0 || p.GPUHourCost < 0 || p.GPUsPerReplica < 0 || p.GPUsPerReplica > 10_000 ||
		p.TargetUsers > 1e9 || p.TargetRPS > 1e9 || p.GPUHourCost > 1e9 || len(p.Currency) > 10 {
		return errors.New("plan: değerler negatif olamaz ve makul aralıkta olmalı (gpus_per_replica 0-10000, currency en fazla 10 karakter)")
	}
	return nil
}

func validatePlan(c Config) error {
	if c.GPUs < 0 || c.GPUs > 10_000 {
		return errors.New("gpus 0-10000 olmalı")
	}
	return validatePlanCfg(c.Plan)
}

// PlanRow is the plan of one run.
type PlanRow struct {
	Name           string   `json:"name"`
	Unit           string   `json:"unit"` // "eşzamanlı kullanıcı" | "istek/s"
	Target         float64  `json:"target"`
	CapLevel       *float64 `json:"capacity_per_replica"` // SLO capacity of one replica; nil = no level met the SLO
	TokPerS        *float64 `json:"out_tok_per_s_at_slo"`
	ItemsPerS      *float64 `json:"items_per_s_at_slo,omitempty"` // embeddings / rerank: texts or documents per second
	Replicas       *int     `json:"replicas"`
	GPUsPerReplica int      `json:"gpus_per_replica"`
	GPUs           *int     `json:"gpus"`
	CostPerHour    *float64 `json:"cost_per_hour"`
	CostPer1MTok   *float64 `json:"cost_per_1m_out_tokens"`
	Currency       string   `json:"currency"`
	Note           string   `json:"note,omitempty"`
}

// gpusPerReplica: plan.gpus_per_replica, else config.gpus, else resolved.gpus (DCGM / nvidia-smi), else 1.
func gpusPerReplica(r *Run, p PlanCfg) int {
	switch {
	case p.GPUsPerReplica > 0:
		return p.GPUsPerReplica
	case r.Config.GPUs > 0:
		return r.Config.GPUs
	case r.Resolved != nil && r.Resolved.GPUs != nil && *r.Resolved.GPUs > 0:
		return *r.Resolved.GPUs
	}
	return 1
}

func planFor(r *Run, p PlanCfg) PlanRow {
	row := PlanRow{Name: r.Name, Unit: "eşzamanlı kullanıcı", Target: p.TargetUsers, GPUsPerReplica: gpusPerReplica(r, p), Currency: p.Currency}
	if r.Config.Load.Mode == "rate" {
		row.Unit, row.Target = "istek/s", p.TargetRPS
	}
	if row.Currency == "" {
		row.Currency = "USD"
	}
	rec := recommend(r)
	if rec == nil || rec.Level <= 0 {
		row.Note = "SLO'yu sağlayan yük seviyesi yok: kapasite hesaplanamaz"
		return row
	}
	row.CapLevel, row.TokPerS = pf(rec.Level), pf(rec.OutTokPerS)
	if rec.ItemsPerS != nil {
		row.ItemsPerS = pf(*rec.ItemsPerS)
	}
	if rec.OutTokPerS > 0 && p.GPUHourCost > 0 {
		row.CostPer1MTok = pf(p.GPUHourCost * float64(row.GPUsPerReplica) / (rec.OutTokPerS * 3600) * 1e6)
	}
	if row.Target > 0 {
		n := int(math.Ceil(row.Target/rec.Level - 1e-9))
		row.Replicas, row.GPUs = &n, ptr(n*row.GPUsPerReplica)
		if p.GPUHourCost > 0 {
			row.CostPerHour = pf(float64(*row.GPUs) * p.GPUHourCost)
		}
	}
	return row
}

// planOf is the plan that applies to r: the report-wide plan if given, else the run's own config.plan (nil = none).
func planOf(r *Run, override *PlanCfg) *PlanCfg {
	if override != nil {
		return override
	}
	return r.Config.Plan
}

// printPlan writes the "Kapasite planı" table; nothing when the run has no plan.
func printPlan(w io.Writer, r *Run, override *PlanCfg) {
	p := planOf(r, override)
	if p == nil {
		return
	}
	row := planFor(r, *p)
	fmt.Fprintf(w, "\nKapasite planı (%s)\n", row.Name)
	if row.CapLevel == nil {
		fmt.Fprintln(w, "  "+row.Note)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  replika başına SLO kapasitesi\t%g %s\n", *row.CapLevel, row.Unit)
	if row.ItemsPerS != nil {
		fmt.Fprintf(tw, "  SLO'da öğe/s\t%.1f\n", *row.ItemsPerS)
	} else {
		fmt.Fprintf(tw, "  SLO'da çıkış tok/s\t%.0f\n", *row.TokPerS)
	}
	if row.Replicas != nil {
		fmt.Fprintf(tw, "  hedef\t%g %s\n", row.Target, row.Unit)
		fmt.Fprintf(tw, "  gereken replika\t%d\n", *row.Replicas)
		fmt.Fprintf(tw, "  gereken GPU\t%d (%d GPU/replika)\n", *row.GPUs, row.GPUsPerReplica)
	} else {
		fmt.Fprintf(tw, "  hedef\ttarget_users / target_rps verilmedi (%s), replika hesaplanmadı\n", row.Unit)
	}
	if row.CostPerHour != nil {
		fmt.Fprintf(tw, "  maliyet / saat\t%.2f %s\n", *row.CostPerHour, row.Currency)
	}
	if row.CostPer1MTok != nil {
		fmt.Fprintf(tw, "  1M çıkış token maliyeti\t%.2f %s\n", *row.CostPer1MTok, row.Currency)
	}
	tw.Flush()
}
