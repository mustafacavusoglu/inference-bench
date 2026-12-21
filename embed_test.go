package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const embedCfg = `{"endpoint":{"type":"url","url":"%s/v1"},"api":"embeddings","dataset":{"input_tokens":64,"batch_size":4},
	"load":{"levels":[1,8],"requests_per_stage":24,"warmup":2},"slo":{"e2e_ms":%s},"prometheus":{"enabled":false},"local_gpu":false}`

func TestEmbeddingsMock(t *testing.T) {
	srv := httptest.NewServer(newMock("emb-model", 1).handler())
	defer srv.Close()
	r := runAgainst(t, srv.URL, fmt.Sprintf(embedCfg, "%s", "500"))
	if c := r.Calibration.TokensPerWord; c < 1.2 || c > 1.4 {
		t.Fatal("calibration from usage.prompt_tokens", c)
	}
	s1, s8 := r.Stages[0], r.Stages[1]
	for _, s := range r.Stages {
		if s.OK != s.Requests || s.OK < 24 || s.Errors != 0 || s.ItemsPerS == nil || s.E2E == nil {
			t.Fatalf("stage %+v", s)
		}
		if s.TTFT != nil || s.TPOT != nil || s.ITL != nil || s.OutTokPerS != 0 {
			t.Fatal("embeddings stage has streaming fields", s.TTFT, s.TPOT)
		}
		if want := 4 * s.ReqPerS; math.Abs(*s.ItemsPerS-want) > 0.1*want {
			t.Fatalf("items/s %v is not batch × req/s %v", *s.ItemsPerS, want)
		}
		if s.InTokPerS <= 0 || s.InTokensMean < 4*50 || s.InTokensMean > 4*80 {
			t.Fatal("input tokens from usage", s.InTokPerS, s.InTokensMean)
		}
	}
	if *s8.ItemsPerS < 1.5**s1.ItemsPerS {
		t.Fatal("concurrency should raise items/s", *s1.ItemsPerS, *s8.ItemsPerS)
	}
	if s8.E2E.P50 <= s1.E2E.P50 {
		t.Fatal("latency should grow with load", s1.E2E.P50, s8.E2E.P50)
	}
	if rec := recommend(r); rec == nil || rec.Level != 8 {
		t.Fatal("generous e2e SLO: expected level 8", rec)
	}
	r.Config.SLO.E2Ems = 1 // nothing can meet 1 ms
	if rec := recommend(r); rec != nil {
		t.Fatal("1 ms e2e SLO must fail", rec.Level)
	}
	r.Config.SLO.E2Ems = (s1.E2E.P95 + s8.E2E.P95) / 2 // between the two levels: only level 1 passes
	if rec := recommend(r); rec == nil || rec.Level != 1 {
		t.Fatalf("e2e SLO between the levels: %+v", rec)
	}
	// the consumers of a run must cope with null TTFT/TPOT
	var out bytes.Buffer
	printStages(&out, r)
	if !strings.Contains(out.String(), "öğe/s") || !strings.Contains(out.String(), "← SLO içi en yüksek") {
		t.Fatal(out.String())
	}
	back, err := parseRunBytes(r.JSON(), "x")
	if err != nil || back.Stages[0].ItemsPerS == nil || back.Config.API != "embeddings" || back.Config.Dataset.BatchSize != 4 {
		t.Fatal(err, back)
	}
	out.Reset()
	if compareRuns(&out, back, back, 10) || !strings.Contains(out.String(), "öğe/s") {
		t.Fatal("compare of equal embeddings runs", out.String())
	}
	back.Config.Plan = &PlanCfg{TargetUsers: 30}
	out.Reset()
	printPlan(&out, back, nil)
	if !strings.Contains(out.String(), "SLO'da öğe/s") || !strings.Contains(out.String(), "gereken replika") {
		t.Fatal(out.String())
	}
	c := capacityOf(back)
	if c.RecItemsPerS == nil || c.PeakItemsPerS == nil || c.RecE2Ep95 == nil || c.RecTTFTp95 != nil {
		t.Fatalf("%+v", c)
	}
	var csv bytes.Buffer
	if err := writeCSV(&csv, []*Run{back}, nil, []string{"items_per_s"}); err != nil || !strings.Contains(csv.String(), "items_per_s") {
		t.Fatal(err, csv.String())
	}
	if html := string(renderReport([][]byte{r.JSON()})); !strings.Contains(html, `"items_per_s":`) {
		t.Fatal("report lacks items_per_s")
	}
	chat, _ := parseRunBytes(r.JSON(), "x")
	chat.Config.API = ""
	if compareCLIErr(t, back, chat) == 0 {
		t.Fatal("embeddings vs chat must not compare")
	}
}

// compareCLIErr runs "ibench compare" on two in-memory runs written to temp files and returns the exit code.
func compareCLIErr(t *testing.T, a, b *Run) int {
	t.Helper()
	dir := t.TempDir()
	var args []string
	for i, r := range []*Run{a, b} {
		f := fmt.Sprintf("%s/r%d.json", dir, i)
		if err := writeJSONFile(f, json.RawMessage(r.JSON())); err != nil {
			t.Fatal(err)
		}
		args = append(args, f)
	}
	return compareCLI(args)
}

func TestRerankMock(t *testing.T) {
	srv := httptest.NewServer(newMock("rr-model", 1).handler())
	defer srv.Close()
	r := runAgainst(t, srv.URL, `{"endpoint":{"type":"url","url":"%s"},"api":"rerank","dataset":{"input_tokens":128,"documents":8},
		"load":{"levels":[2,8],"requests_per_stage":16,"warmup":0},"prometheus":{"enabled":false},"local_gpu":false}`)
	if r.Config.SLO.E2Ems != defaultE2EMs || r.Config.Dataset.Documents != 8 {
		t.Fatal("defaults", r.Config.SLO)
	}
	if c := r.Calibration.TokensPerWord; c < 1.2 || c > 1.4 {
		t.Fatal("calibration from usage.total_tokens", c)
	}
	for _, s := range r.Stages {
		if s.OK != s.Requests || s.OK < 16 || s.ItemsPerS == nil || s.TTFT != nil {
			t.Fatalf("%+v", s)
		}
		if want := 8 * s.ReqPerS; math.Abs(*s.ItemsPerS-want) > 0.1*want {
			t.Fatalf("docs/s %v vs %v", *s.ItemsPerS, want)
		}
		if s.InTokensMean < 8*100 { // 8 documents of ~128 tokens plus the query
			t.Fatal("tokens per request", s.InTokensMean)
		}
	}
}

// A server that answers with the wrong number of items for a batch: every measured request is an error.
func TestEmbeddingsBatchMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"bad"}]}`)
			return
		}
		var body struct{ Input []string }
		json.NewDecoder(r.Body).Decode(&body)
		n := len(body.Input)
		if n > 1 {
			n--
		}
		data := make([]string, n)
		for i := range data {
			data[i] = fmt.Sprintf(`{"index":%d,"embedding":[0.1,0.2]}`, i)
		}
		fmt.Fprintf(w, `{"data":[%s],"usage":{"prompt_tokens":%d}}`, strings.Join(data, ","), 10*len(body.Input))
	}))
	defer srv.Close()
	r := runAgainst(t, srv.URL, fmt.Sprintf(embedCfg, "%s", "500")) // batch_size 4
	for _, s := range r.Stages {
		if s.OK != 0 || s.Errors != s.Requests || s.Errors < 24 || len(s.ErrorSamples) == 0 || !strings.Contains(s.ErrorSamples[0].Error, "4 istendi, 3 geldi") {
			t.Fatalf("batch mismatch must be an error: %+v", s)
		}
		if s.ItemsPerS != nil {
			t.Fatal("no successful request, no items/s")
		}
	}
	if recommend(r) != nil {
		t.Fatal("failed stages cannot be in the SLO")
	}
	var out bytes.Buffer
	printStages(&out, r) // all-failed stages must print, not crash
	back, _ := parseRunBytes(r.JSON(), "x")
	if compareRuns(&out, back, back, 10) {
		t.Fatal("no capacity, no drop")
	}
}

func TestCheckItems(t *testing.T) {
	for _, c := range []struct {
		kind, body string
		want       int
		err        string
	}{
		{apiEmbeddings, `{"data":[{"embedding":[1,2]},{"embedding":[3]}]}`, 2, ""},
		{apiEmbeddings, `{"data":[{"embedding":[1,2]}]}`, 2, "2 istendi, 1 geldi"},
		{apiEmbeddings, `{"data":[{"embedding":[]}]}`, 1, "boş"},
		{apiEmbeddings, `{"data":[{"embedding":"AAAA"}]}`, 1, "sayı dizisi"},
		{apiEmbeddings, `<html>`, 1, "JSON değil"},
		{apiEmbeddings, `{"error":{"message":"boom"}}`, 1, "yanıt hatası"},
		{apiRerank, `{"results":[{"index":1},{"index":0}],"usage":{"total_tokens":9}}`, 2, ""},
		{apiRerank, `{"results":[{"index":1},{"index":1}]}`, 2, "tekrarlı"},
		{apiRerank, `{"results":[{"index":5}]}`, 1, "geçersiz"},
		{apiRerank, `{"results":[]}`, 3, "3 istendi, 0 geldi"},
	} {
		n, _, err := checkItems(c.kind, []byte(c.body), c.want)
		if (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) || (err == nil && n != c.want) {
			t.Errorf("%s %s: n=%d err=%v, want %q", c.kind, c.body, n, err, c.err)
		}
	}
	if _, in, _ := checkItems(apiRerank, []byte(`{"results":[{"index":0}],"usage":{"total_tokens":9}}`), 1); in != 9 {
		t.Fatal("rerank usage", in)
	}
}

func TestAPIConfig(t *testing.T) {
	base := `{"endpoint":{"type":"url","url":"http://x"},%s}`
	for _, c := range []struct{ body, err string }{
		{`"api":"embeddings"`, ""},
		{`"api":"rerank","dataset":{"documents":32}`, ""},
		{`"api":"chat"`, ""},
		{`"api":"images"`, "api:"},
		{`"api":"embeddings","dataset":{"type":"sharegpt"}`, "synthetic"},
		{`"api":"embeddings","dataset":{"batch_size":99999}`, "batch_size"},
		{`"api":"rerank","dataset":{"documents":-1}`, "documents"},
		{`"api":"embeddings","slo":{"e2e_ms":-5}`, ""}, // a negative value is not the default: rejected below
	} {
		cfg, err := parseConfig([]byte(fmt.Sprintf(base, c.body)))
		if strings.Contains(c.body, "-5") {
			if err == nil {
				t.Errorf("%s: negative e2e_ms accepted", c.body)
			}
			continue
		}
		if (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %v", c.body, err)
		}
		if err == nil && cfg.apiKind() == apiEmbeddings && (cfg.Dataset.BatchSize != 1 || cfg.SLO.E2Ems != defaultE2EMs) {
			t.Errorf("defaults: %+v %+v", cfg.Dataset, cfg.SLO)
		}
		if err == nil && cfg.apiKind() == apiChat && cfg.SLO.E2Ems != 0 {
			t.Error("chat config must not get an e2e SLO")
		}
	}
}

func TestEmbeddingsExampleConfig(t *testing.T) {
	b, err := os.ReadFile("embeddings.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if c, err := parseConfig(b); err != nil || c.apiKind() != apiEmbeddings || c.Dataset.BatchSize != 16 || c.SLO.E2Ems != 1000 {
		t.Fatal(err, c.Dataset, c.SLO)
	}
}

// load.search finds the highest level in the e2e SLO for an embeddings run.
func TestEmbeddingsSearch(t *testing.T) {
	srv := httptest.NewServer(newMock("emb-model", 1).handler())
	defer srv.Close()
	r := runAgainst(t, srv.URL, `{"endpoint":{"type":"url","url":"%s"},"api":"embeddings","dataset":{"input_tokens":64,"batch_size":2},
		"load":{"search":{"min":1,"max":16,"max_steps":6},"requests_per_stage":16,"warmup":0},"slo":{"e2e_ms":40},
		"prometheus":{"enabled":false},"local_gpu":false}`)
	if r.Search == nil || r.Search.FoundLevel == nil {
		t.Fatalf("search found no level: %+v", r.Search)
	}
	rec := recommend(r)
	if rec == nil || rec.Level != *r.Search.FoundLevel || rec.E2E.P95 > 40 {
		t.Fatalf("search %v vs recommend %+v", *r.Search.FoundLevel, rec)
	}
	var out bytes.Buffer
	printStages(&out, r)
	if !strings.Contains(out.String(), "otomatik arama") {
		t.Fatal(out.String())
	}
}
