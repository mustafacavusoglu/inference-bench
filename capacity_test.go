package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// synthRun is a run with one stage per (level, ttft p95, out tok/s); SLO ttft 100 ms, tpot 50 ms.
func synthRun(name, mode string, stages ...[3]float64) *Run {
	r := &Run{Name: name, Status: "done"}
	r.Config.SLO = SLO{TTFTms: 100, TPOTms: 50}
	r.Config.Load.Mode = mode
	for _, s := range stages {
		r.Stages = append(r.Stages, Stage{Level: s[0], Requests: 100, OK: 100, OutTokPerS: s[2],
			TTFT: &Dist{P50: s[1] / 2, P95: s[1]}, TPOT: &Dist{P50: 10, P95: 20}})
	}
	return r
}

func writeRun(t *testing.T, dir, name string, r *Run) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, r.JSON(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanMath(t *testing.T) {
	// SLO capacity is level 8 (level 16 breaks the TTFT SLO) at 400 tok/s
	r := synthRun("a", "concurrency", [3]float64{1, 20, 50}, [3]float64{8, 90, 400}, [3]float64{16, 300, 600})
	row := planFor(r, PlanCfg{TargetUsers: 500, GPUsPerReplica: 2, GPUHourCost: 2.5, Currency: "EUR"})
	if *row.CapLevel != 8 || *row.Replicas != 63 || *row.GPUs != 126 || row.Currency != "EUR" { // ceil(500/8) = 63
		t.Fatalf("%+v", row)
	}
	if got := *row.CostPerHour; got != 126*2.5 {
		t.Errorf("cost/h %v", got)
	}
	if got, want := *row.CostPer1MTok, 2.5*2/(400.0*3600)*1e6; got < want-1e-9 || got > want+1e-9 { // 3.47
		t.Errorf("cost/1M tok %v want %v", got, want)
	}
	// exact division does not add a replica; GPU count falls back to config.gpus, then resolved.gpus, then 1
	if row = planFor(r, PlanCfg{TargetUsers: 16}); *row.Replicas != 2 || *row.GPUs != 2 || row.CostPerHour != nil || row.CostPer1MTok != nil || row.Currency != "USD" {
		t.Errorf("%+v", row)
	}
	r.Config.GPUs = 4
	if row = planFor(r, PlanCfg{TargetUsers: 9}); *row.GPUs != 8 || row.GPUsPerReplica != 4 {
		t.Errorf("config.gpus: %+v", row)
	}
	r.Config.GPUs, r.Resolved = 0, &Resolved{GPUs: ptr(3)}
	if row = planFor(r, PlanCfg{TargetUsers: 9}); row.GPUsPerReplica != 3 {
		t.Errorf("resolved.gpus: %+v", row)
	}
	// no target: capacity and token cost only
	if row = planFor(r, PlanCfg{GPUHourCost: 1}); row.Replicas != nil || row.CostPer1MTok == nil {
		t.Errorf("%+v", row)
	}
	// rate mode uses target_rps
	rr := synthRun("r", "rate", [3]float64{2, 50, 100}, [3]float64{5, 80, 250})
	if row = planFor(rr, PlanCfg{TargetUsers: 1000, TargetRPS: 12}); row.Unit != "istek/s" || *row.Replicas != 3 {
		t.Errorf("rate: %+v", row)
	}
	// no level meets the SLO: no division by zero, a note instead
	bad := synthRun("bad", "concurrency", [3]float64{1, 500, 50})
	row = planFor(bad, PlanCfg{TargetUsers: 10, GPUHourCost: 2})
	if row.CapLevel != nil || row.Replicas != nil || row.CostPer1MTok != nil || row.Note == "" {
		t.Errorf("no SLO: %+v", row)
	}
	var sb strings.Builder
	bad.Config.Plan = &PlanCfg{TargetUsers: 10}
	printPlan(&sb, bad, nil)
	if !strings.Contains(sb.String(), "SLO'yu sağlayan yük seviyesi yok") {
		t.Errorf("print: %s", sb.String())
	}
	sb.Reset()
	r.Config.Plan = &PlanCfg{TargetUsers: 500, GPUHourCost: 2.5}
	printPlan(&sb, r, nil)
	if !strings.Contains(sb.String(), "gereken replika") || !strings.Contains(sb.String(), "63") {
		t.Errorf("print: %s", sb.String())
	}
}

func TestPlanConfigAndReportSpec(t *testing.T) {
	c, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://a"},"gpus":2,"plan":{"target_users":500,"gpu_hour_cost":2.5}}`))
	if err != nil || c.GPUs != 2 || c.Plan.TargetUsers != 500 {
		t.Fatal(c.Plan, err)
	}
	for _, bad := range []string{`"plan":{"target_users":-1}`, `"gpus":-1`, `"plan":{"gpu_hour_cost":-2}`} {
		if _, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://a"},` + bad + `}`)); err == nil {
			t.Errorf("must be rejected: %s", bad)
		}
	}
	dir := t.TempDir()
	writeRun(t, dir, "a.json", synthRun("a", "concurrency", [3]float64{1, 20, 50}))
	os.WriteFile(filepath.Join(dir, "r.json"), []byte(`{"runs":["a.json"],"plan":{"target_users":500,"currency":"TRY"}}`), 0o644)
	runs, view, err := loadReportSpec(filepath.Join(dir, "r.json"))
	if err != nil || !strings.Contains(string(view), `"plan":{"target_users":500,"currency":"TRY"}`) {
		t.Fatalf("%v %s", err, view)
	}
	if html := string(renderReportView(runs, view)); !strings.Contains(html, "planSection") || !strings.Contains(html, `"currency":"TRY"`) {
		t.Fatal("plan not in the report")
	}
	os.WriteFile(filepath.Join(dir, "r.json"), []byte(`{"runs":["a.json"],"plan":{"target_rps":-1}}`), 0o644)
	if _, _, err := loadReportSpec(filepath.Join(dir, "r.json")); err == nil {
		t.Error("negative plan value must be rejected")
	}
}

func TestCSV(t *testing.T) {
	a := synthRun("a", "concurrency", [3]float64{1, 20, 50}, [3]float64{8, 90, 400}, [3]float64{16, 300, 600})
	b := synthRun("b", "concurrency", [3]float64{1, 30, 40})
	var buf bytes.Buffer
	if err := writeCSV(&buf, []*Run{a, b}, []string{"", "Beta"}, []string{"ttft.p95", "req_per_s", "server.queue_ms"}); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil || len(rows) != 5 {
		t.Fatalf("%v %d rows", err, len(rows))
	}
	head := strings.Join(rows[0], ",")
	if !strings.HasPrefix(head, "run,mode,level,slo_capacity,requests,ok,errors,req_per_s,out_tok_per_s,") || !strings.HasSuffix(head, ",goodput_pct,server.queue_ms") || strings.Count(head, "ttft.p95") != 1 {
		t.Fatalf("header: %s", head)
	}
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	if r := rows[2]; r[0] != "a" || r[2] != "8" || r[3] != "true" || r[col["out_tok_per_s"]] != "400" || r[col["ttft.p95"]] != "90" || r[col["server.queue_ms"]] != "" {
		t.Errorf("row: %v", r)
	}
	if rows[3][3] != "false" || rows[4][0] != "Beta" {
		t.Errorf("rows: %v %v", rows[3], rows[4])
	}

	dir := t.TempDir()
	pa := writeRun(t, dir, "a.json", a)
	out := filepath.Join(dir, "o.csv")
	if c := reportCSVCLI("", out, []string{pa}); c != 0 {
		t.Fatal("exit", c)
	}
	if s, _ := os.ReadFile(out); strings.Count(string(s), "\n") != 4 {
		t.Errorf("file: %s", s)
	}
	os.WriteFile(filepath.Join(dir, "r.json"), []byte(`{"runs":[{"file":"a.json","name":"Alfa"}],"metrics":["gpu.util_mean"]}`), 0o644)
	if c := reportCSVCLI(filepath.Join(dir, "r.json"), out, nil); c != 0 {
		t.Fatal("exit", c)
	}
	if s, _ := os.ReadFile(out); !strings.Contains(string(s), "gpu.util_mean") || !strings.Contains(string(s), "Alfa,") {
		t.Errorf("-f file: %s", s)
	}
	if c := reportCSVCLI("", out, nil); c != 2 {
		t.Error("no input must exit 2, got", c)
	}
}

func TestCompareGate(t *testing.T) {
	base := synthRun("base", "concurrency", [3]float64{1, 20, 50}, [3]float64{8, 90, 400}, [3]float64{16, 300, 600})
	same := synthRun("new", "concurrency", [3]float64{1, 22, 50}, [3]float64{8, 95, 390}, [3]float64{16, 300, 600})   // -2.5% tok/s
	slower := synthRun("new", "concurrency", [3]float64{1, 20, 50}, [3]float64{8, 90, 300}, [3]float64{16, 300, 600}) // -25% tok/s
	lowerCap := synthRun("new", "concurrency", [3]float64{1, 20, 50}, [3]float64{8, 150, 400})                        // capacity 8 -> 1
	none := synthRun("new", "concurrency", [3]float64{1, 500, 50})
	var sb strings.Builder
	if compareRuns(&sb, base, same, 10) || !strings.Contains(sb.String(), "gerileme yok") || !strings.Contains(sb.String(), "TTFT p95 ms @ 8") {
		t.Errorf("no drop:\n%s", sb.String())
	}
	sb.Reset()
	if !compareRuns(&sb, base, slower, 10) || !strings.Contains(sb.String(), "-25.0%") || !strings.Contains(sb.String(), "DÜŞÜŞ") {
		t.Errorf("tok/s drop:\n%s", sb.String())
	}
	if compareRuns(&sb, base, slower, 30) {
		t.Error("-max-drop 30 must accept a 25% drop")
	}
	if !compareRuns(&sb, base, lowerCap, 10) || !compareRuns(&sb, base, none, 10) {
		t.Error("capacity drop / lost capacity must fail")
	}
	if compareRuns(&sb, none, base, 10) {
		t.Error("an improvement from no capacity must not fail")
	}

	dir := t.TempDir()
	pb, pn, ps := writeRun(t, dir, "b.json", base), writeRun(t, dir, "n.json", same), writeRun(t, dir, "s.json", slower)
	if c := compareCLI([]string{pb, pn}); c != 0 {
		t.Errorf("exit %d, 0 expected", c)
	}
	if c := compareCLI([]string{pb, ps}); c != 3 {
		t.Errorf("exit %d, 3 expected", c)
	}
	if c := compareCLI([]string{pb, ps, "-max-drop", "30"}); c != 0 { // flag after the files
		t.Errorf("exit %d, 0 expected", c)
	}
	if c := compareCLI([]string{pb}); c != 2 {
		t.Errorf("one file: exit %d, 2 expected", c)
	}
	if c := compareCLI([]string{pb, filepath.Join(dir, "yok.json")}); c != 2 {
		t.Errorf("missing file: exit %d, 2 expected", c)
	}
	if c := compareCLI([]string{pb, pn, "-max-drop", "-1"}); c != 2 {
		t.Errorf("negative max-drop: exit %d, 2 expected", c)
	}
}

func TestFailUnder(t *testing.T) {
	r := synthRun("a", "concurrency", [3]float64{1, 20, 50}, [3]float64{8, 90, 400}, [3]float64{16, 300, 600})
	for _, c := range []struct {
		n     float64
		under bool
	}{{0, false}, {8, false}, {8.5, true}, {-1, false}} {
		if underCapacity(r, c.n) != c.under {
			t.Errorf("fail-under %g: want %v", c.n, c.under)
		}
	}
	if underCapacity(synthRun("n", "concurrency", [3]float64{1, 500, 50}), 0) || !underCapacity(synthRun("n", "concurrency", [3]float64{1, 500, 50}), 1) {
		t.Error("no SLO level: only fails when N > 0")
	}

	srv := httptest.NewServer(newMock("mock-model", 1).handler())
	defer srv.Close()
	cfg := filepath.Join(t.TempDir(), "c.json")
	body := func(extra string) string {
		return fmt.Sprintf(`{"endpoint":{"type":"url","url":"%s"},"dataset":{"input_tokens":40,"output_tokens":8},
			"load":{"levels":[1,2],"requests_per_stage":6,"warmup":0},"slo":{"ttft_ms":5000,"tpot_ms":500},
			"prometheus":{"enabled":false},"local_gpu":false%s}`, srv.URL, extra)
	}
	os.WriteFile(cfg, []byte(body("")), 0o644)
	for n, want := range map[float64]int{0: 0, 2: 0, 3: 3} {
		if c := runCLIGate(cfg, filepath.Join(t.TempDir(), "run.json"), "", n); c != want {
			t.Errorf("run -fail-under %g: exit %d, %d expected", n, c, want)
		}
	}
	// multi-target: any target under the gate gives exit 3
	multi := filepath.Join(t.TempDir(), "m.json")
	os.WriteFile(multi, []byte(fmt.Sprintf(`{"dataset":{"input_tokens":40,"output_tokens":8},"load":{"levels":[1,2],"requests_per_stage":6,"warmup":0},
		"slo":{"ttft_ms":5000,"tpot_ms":500},"prometheus":{"enabled":false},"local_gpu":false,"plan":{"target_users":10},
		"targets":[{"name":"a","endpoint":{"type":"url","url":"%s"}},{"name":"b","endpoint":{"type":"url","url":"%s"},"load":{"levels":[1]}}]}`, srv.URL, srv.URL)), 0o644)
	if c := runCLIGate(multi, filepath.Join(t.TempDir(), "o"), "", 2); c != 3 { // b only reaches level 1
		t.Errorf("multi under: exit %d, 3 expected", c)
	}
	if c := runCLIGate(multi, filepath.Join(t.TempDir(), "o"), "", 1); c != 0 {
		t.Errorf("multi ok: exit %d, 0 expected", c)
	}
}
