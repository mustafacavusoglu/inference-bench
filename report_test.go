package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testRun = `{"name":"%s","config":{"slo":{"ttft_ms":2000,"tpot_ms":100},"load":{"mode":"concurrency"}},"stages":[]}`

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestReportSpec(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"runs/a.json": strings.Replace(testRun, "%s", "a", 1),
		"runs/b.json": strings.Replace(testRun, "%s", "b", 1),
		"report.json": `{"title":"Llama ↔ Qwen","runs":["runs/a.json",{"file":"runs/b.json","name":"Qwen"}],"metrics":["out_tok_per_s","ttft.p95","gpu.util_mean"]}`,
	})
	runs, view, err := loadReportSpec(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || !strings.Contains(string(view), `"names":["","Qwen"]`) || !strings.Contains(string(view), `"label":"TTFT p95","unit":"ms"`) {
		t.Fatalf("runs %d view %s", len(runs), view)
	}
	html := string(renderReportView(runs, view))
	for _, p := range []string{"/*PLOTLY*/", "/*RUNS*/", "/*VIEW*/"} {
		if strings.Contains(html, p) {
			t.Fatal("placeholder left:", p)
		}
	}
	if !strings.Contains(html, `"key":"gpu.util_mean"`) {
		t.Fatal("view not embedded")
	}

	bad := map[string]string{
		"unknown metric": `{"runs":["runs/a.json"],"metrics":["ttft.p96"]}`,
		"duplicate":      `{"runs":["runs/a.json"],"metrics":["ttft.p95","ttft.p95"]}`,
		"unknown field":  `{"runs":["runs/a.json"],"metric":["ttft.p95"]}`,
		"unknown in run": `{"runs":[{"file":"runs/a.json","label":"x"}]}`,
		"no runs":        `{"runs":[]}`,
		"too many runs":  `{"runs":["runs/a.json","runs/a.json","runs/a.json","runs/a.json","runs/a.json","runs/a.json","runs/a.json","runs/a.json","runs/a.json"]}`,
		"missing file":   `{"runs":["runs/nope.json"]}`,
		"empty file":     `{"runs":[""]}`,
		"not a run":      `{"runs":["report.json"]}`,
	}
	for name, body := range bad {
		p := filepath.Join(dir, "bad.json")
		os.WriteFile(p, []byte(body), 0o644)
		if _, _, err := loadReportSpec(p); err == nil {
			t.Error(name, "must be rejected")
		}
	}
	if _, err := loadRunFile(writeFiles(t, map[string]string{"x": strings.Replace(testRun, "%s", "a", 1) + "]"}) + "/x"); err == nil {
		t.Error("trailing data must be rejected")
	}
	os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`{"runs":["runs/a.json"]} {}`), 0o644)
	if _, _, err := loadReportSpec(filepath.Join(dir, "bad.json")); err == nil {
		t.Error("trailing data after the report file must be rejected")
	}
}

// A hand-written run or report file must not be able to close the <script> tags of the report.
func TestReportNoScriptBreakout(t *testing.T) {
	evil := `</script><script>alert(1)</script><!--`
	dir := writeFiles(t, map[string]string{
		"a.json":      strings.Replace(testRun, "%s", evil+" /*VIEW*/ /*RUNS*/", 1),
		"report.json": `{"title":"` + strings.ReplaceAll(evil, "/", `\/`) + `","runs":[{"file":"a.json","name":"` + evil + `"}],"metrics":["ttft.p95"]}`,
	})
	runs, view, err := loadReportSpec(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	html := string(renderReportView(runs, view))
	tmpl := string(mustRead("web/report.html"))
	if strings.Count(html, "</script>") != strings.Count(tmpl, "</script>") || strings.Contains(html, "alert(1)</script>") {
		t.Fatal("run data broke out of the script tag")
	}
	if !strings.Contains(html, `/*VIEW*/ /*RUNS*/`) { // placeholders inside data stay as data
		t.Fatal("placeholder inside data was substituted")
	}
	// markup in a numeric field (the report writes these without esc) must be refused
	p := writeFiles(t, map[string]string{"x": `{"config":{"slo":{}},"stages":[{"errors":"<img src=x onerror=alert(1)>"}]}`}) + "/x"
	if _, err := loadRunFile(p); err == nil {
		t.Fatal("string in a numeric stage field must be rejected")
	}
}

func TestReportSections(t *testing.T) {
	dir := writeFiles(t, map[string]string{"a.json": strings.Replace(testRun, "%s", "a", 1)})
	load := func(body string) (string, error) {
		p := filepath.Join(dir, "r.json")
		os.WriteFile(p, []byte(body), 0o644)
		_, view, err := loadReportSpec(p)
		return string(view), err
	}
	view, err := load(`{"runs":["a.json"],"sections":["kpis","insights","summary"]}`)
	if err != nil || !strings.Contains(view, `"sections":["kpis","insights","summary"]`) {
		t.Fatalf("valid subset: %v %s", err, view)
	}
	for _, body := range []string{`{"runs":["a.json"]}`, `{"runs":["a.json"],"sections":[]}`} {
		if view, err = load(body); err != nil || strings.Contains(view, "sections") {
			t.Fatalf("omitted/empty sections: %v %s", err, view)
		}
	}
	if _, err = load(`{"runs":["a.json"],"sections":["summary","chart"]}`); err == nil || !strings.Contains(err.Error(), `bilinmeyen bölüm "chart" (geçerli: summary, charts, table, insights, timeline, kpis)`) {
		t.Errorf("unknown section: %v", err)
	}
	if _, err = load(`{"runs":["a.json"],"sections":["table","table"]}`); err == nil {
		t.Error("duplicate section must be rejected")
	}
}
