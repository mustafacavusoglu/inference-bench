package main

// api "embeddings" and "rerank": benchmark a vLLM pooling model (RAG retrieval) instead of chat.
// POST /v1/embeddings {model, input:[texts]} and POST /v1/rerank {model, query, documents:[...]}.
// Not streamed, so only the end-to-end time exists (TTFT/TPOT/ITL stay null). Throughput is requests/s,
// items/s (texts or documents) and input tokens/s. The SLO is slo.e2e_ms on the p95 E2E.
// The chat hooks in engine.go (send, buildPool, calibrate, runLevel, meetsSLO) call into this file.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"text/tabwriter"
	"time"
)

const (
	apiChat       = "chat"
	apiEmbeddings = "embeddings"
	apiRerank     = "rerank"

	defaultBatchSize = 1
	defaultDocuments = 16
	defaultE2EMs     = 1000
	rerankQueryToks  = 32 // the rerank query is short: min(dataset.input_tokens, this)
)

func (c Config) apiKind() string {
	if c.API == "" {
		return apiChat
	}
	return c.API
}

// itemsAPI: a non-streaming pooling API whose request carries several items (texts / documents).
func (c Config) itemsAPI() bool { return c.apiKind() != apiChat }

// itemsPerReq is the texts (embeddings) or documents (rerank) of one request.
func (c Config) itemsPerReq() int {
	if c.apiKind() == apiRerank {
		return c.Dataset.Documents
	}
	return c.Dataset.BatchSize
}

// tokensNeeded is the longest sequence one request puts in the model (for the max_model_len warning).
func (c Config) tokensNeeded() int {
	d := c.Dataset
	if c.itemsAPI() {
		if c.apiKind() == apiRerank { // query + document form one pair
			return d.InputTokens + min(d.InputTokens, rerankQueryToks)
		}
		return d.InputTokens
	}
	return d.InputTokens + d.SharedPrefixTokens + d.OutputTokens
}

// applyAPIDefaults fills batch_size, documents and slo.e2e_ms; chat configs stay unchanged.
func (c *Config) applyAPIDefaults() {
	if !c.itemsAPI() {
		return
	}
	if c.Dataset.BatchSize == 0 {
		c.Dataset.BatchSize = defaultBatchSize
	}
	if c.Dataset.Documents == 0 {
		c.Dataset.Documents = defaultDocuments
	}
	if c.SLO.E2Ems == 0 {
		c.SLO.E2Ems = defaultE2EMs
	}
}

func (c Config) validateAPI() error {
	switch c.apiKind() {
	case apiChat:
		return nil
	case apiEmbeddings, apiRerank:
	default:
		return errors.New("api: chat | embeddings | rerank")
	}
	d := c.Dataset
	switch {
	case d.Type != "synthetic":
		return errors.New("embeddings/rerank için dataset.type yalnızca synthetic olabilir")
	case d.BatchSize < 1 || d.BatchSize > 4096:
		return errors.New("dataset.batch_size 1-4096 olmalı")
	case d.Documents < 1 || d.Documents > 4096:
		return errors.New("dataset.documents 1-4096 olmalı")
	case max(d.BatchSize, d.Documents)*d.InputTokens > 1<<20:
		return errors.New("istek başına toplam giriş (batch_size veya documents × input_tokens) en fazla 1 048 576 token olabilir")
	case c.SLO.E2Ems <= 0:
		return errors.New("slo.e2e_ms pozitif olmalı")
	}
	return nil
}

// ---------------------------------------------------------------- requests

// text is one synthetic input of about tokens tokens. The random lead words (nonce) keep two inputs from
// sharing a first KV block, so vLLM's prefix cache cannot skip the work.
func (rn *Runner) text(tokens int) string {
	return rn.nonce() + " " + rn.words(max(1, rn.wordsFor(tokens)-nonceWords))
}

// buildItemsPool makes n requests. Req.Messages carries the inputs: embeddings = the texts; rerank =
// the query (role "query") first, then the documents.
func (rn *Runner) buildItemsPool(n int) ([]Req, error) {
	ds := rn.cfg.Dataset
	pool := make([]Req, 0, n)
	for i := 0; i < n; i++ {
		var msgs []Message
		if rn.cfg.apiKind() == apiRerank {
			msgs = append(msgs, Message{"query", rn.text(min(ds.InputTokens, rerankQueryToks))})
		}
		for j := 0; j < rn.cfg.itemsPerReq(); j++ {
			isl := max(1, int(math.Round(rn.rnd.NormFloat64()*ds.InputStd+float64(ds.InputTokens))))
			msgs = append(msgs, Message{"user", rn.text(isl)})
		}
		pool = append(pool, Req{Messages: msgs})
	}
	return pool, nil
}

// sendItems sends one embeddings / rerank request and validates the shape of the answer.
// Result: Start..Last is the E2E time (the body is read completely), Out = items in the answer,
// In = prompt tokens from usage (-1 when the server sends none).
func (rn *Runner) sendItems(ctx context.Context, rq Req, arrival time.Time) (r Result) {
	var path string
	var body map[string]any
	var texts []string
	for _, m := range rq.Messages {
		if s, ok := m.Content.(string); ok && m.Role != "query" {
			texts = append(texts, s)
		}
	}
	if rn.cfg.apiKind() == apiRerank {
		path = "/v1/rerank"
		body = map[string]any{"model": rn.model, "query": rq.Messages[0].Content, "documents": texts}
	} else {
		path = "/v1/embeddings"
		body = map[string]any{"model": rn.model, "input": texts}
	}
	b, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(rn.cfg.Load.TimeoutS*float64(time.Second)))
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", rn.root+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	withAuth(req, rn.auth)

	rn.inflight.Add(1)
	defer rn.inflight.Add(-1)
	r.In = -1
	r.Start = time.Now()
	r.Arrival = r.Start
	if !arrival.IsZero() {
		r.Arrival = arrival
	}
	resp, err := rn.client.Do(req)
	if err != nil {
		r.Err = shortErr(err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, 160))
		r.Err = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, eb)
		return
	}
	// an embedding of 4096 floats is ~80 KB as JSON text; more than 128 KB per item is not a real answer
	limit := int64(1<<20) + int64(max(rn.cfg.Dataset.BatchSize, rn.cfg.Dataset.Documents, 1))*(128<<10)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	r.Last = time.Now()
	r.First = r.Last
	if err == nil && int64(len(raw)) > limit {
		err = fmt.Errorf("yanıt çok büyük (> %d MB)", limit>>20)
	}
	if err != nil {
		r.Err = shortErr(err)
		return
	}
	n, in, err := checkItems(rn.cfg.apiKind(), raw, len(texts))
	if err != nil {
		r.Err = err.Error()
		return
	}
	r.Out, r.In, r.OK = n, in, true
	return
}

// checkItems validates an answer to a request with want items and returns (items, prompt tokens or -1).
func checkItems(kind string, raw []byte, want int) (int, int, error) {
	var doc struct {
		Data []struct {
			Index     int             `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
		Results []struct {
			Index int `json:"index"`
		} `json:"results"`
		Usage *struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, -1, fmt.Errorf("yanıt JSON değil: %.100s", err.Error())
	}
	if len(doc.Error) > 0 && string(doc.Error) != "null" {
		return 0, -1, fmt.Errorf("yanıt hatası: %.160s", doc.Error)
	}
	got := len(doc.Data)
	if kind == apiRerank {
		got = len(doc.Results)
	}
	if got != want {
		return 0, -1, fmt.Errorf("yanıttaki öğe sayısı uyuşmuyor: %d istendi, %d geldi", want, got)
	}
	if kind == apiRerank {
		seen := make(map[int]bool, got)
		for _, x := range doc.Results {
			if x.Index < 0 || x.Index >= want || seen[x.Index] {
				return 0, -1, fmt.Errorf("rerank sonucunda geçersiz ya da tekrarlı index: %d", x.Index)
			}
			seen[x.Index] = true
		}
	} else {
		for _, x := range doc.Data {
			if len(x.Embedding) < 3 || x.Embedding[0] != '[' { // "[]" is 2 bytes: empty vector; a base64 string is not a vector
				return 0, -1, errors.New("yanıttaki embedding bir sayı dizisi değil ya da boş")
			}
		}
	}
	in := -1
	if u := doc.Usage; u != nil {
		if kind == apiRerank && u.TotalTokens > 0 {
			in = u.TotalTokens
		} else if u.PromptTokens > 0 {
			in = u.PromptTokens
		}
	}
	return got, in, nil
}

// calibrateItems measures tokens/word with two one-item requests, from usage (no tokenizer download).
// The chat calibration (max_tokens, ignore_eos) does not apply to these APIs.
func (rn *Runner) calibrateItems(ctx context.Context) error {
	mk := func(words int) Req {
		msgs := []Message{{"user", rn.wordsWith(rn.nrnd, words)}}
		if rn.cfg.apiKind() == apiRerank {
			msgs = append([]Message{{"query", rn.wordsWith(rn.nrnd, 4)}}, msgs...)
		}
		return Req{Messages: msgs}
	}
	r1 := rn.sendItems(ctx, mk(100), time.Time{})
	if !r1.OK {
		return fmt.Errorf("ilk istek başarısız: %s", r1.Err)
	}
	rn.estE2E = r1.Last.Sub(r1.Start)
	r2 := rn.sendItems(ctx, mk(600), time.Time{})
	cal := &Calibration{TokensPerWord: 1.3}
	if r1.In > 0 && r2.OK && r2.In > r1.In {
		a := min(max(float64(r2.In-r1.In)/500, 0.2), 5) // a server's usage cannot make a word 0.002 tokens
		cal = &Calibration{TokensPerWord: round(a, 3), OverheadTokens: math.Round(float64(r1.In) - 100*a)}
	} else {
		rn.warn("Endpoint usage bilgisi döndürmüyor; token sayıları yaklaşık")
	}
	rn.run.update(func() { rn.run.Calibration = cal })
	return nil
}

// ---------------------------------------------------------------- statistics

// summarizeItems turns the results of one level into a Stage. It reuses summarize for the window, the
// error counts and the E2E distribution, then moves the numbers to the fields of these APIs: items_per_s,
// e2e, goodput by E2E. Rates use the same window and the same share() of each request as req_per_s, so
// items_per_s = req_per_s × items per request and in_tok_per_s = req_per_s × input tokens per request.
func summarizeItems(level float64, res []Result, slo SLO) Stage {
	s := summarize(level, res, slo)
	if s.OK == 0 {
		return s
	}
	var good, items, in float64
	for _, r := range res {
		if !r.OK {
			continue
		}
		w := share(r, s.winStart, s.winEnd)
		items += w * float64(r.Out) // Result.Out = items in the answer
		if r.In > 0 {
			in += w * float64(r.In)
		}
		if !r.Warm && ms(r.Last.Sub(r.Arrival)) <= slo.E2Ems {
			good++
		}
	}
	dur := s.winS
	s.ItemsPerS = ptr(round(items/dur, 2))
	s.InTokPerS = round(in/dur, 1)
	s.TotalTokPerS = s.InTokPerS
	s.OutTokPerS, s.SteadyOutTokS, s.OutTokensMean = 0, nil, 0
	s.TTFT, s.TTFO, s.TPOT, s.ITL, s.Decode, s.UserTokPerS = nil, nil, nil, nil, nil, nil
	s.GoodputPct = round(good/float64(s.Requests)*100, 1)
	s.GoodputRPS = round(good/float64(s.OK)*s.ReqPerS, 3)
	for i := range s.Samples { // [ttft, tpot, e2e, in, items]: no first token or per-token time here
		s.Samples[i][0], s.Samples[i][1] = nil, nil
	}
	return s
}

// summarizeStage picks the summary for the API kind of the run.
func (rn *Runner) summarizeStage(level float64, res []Result) Stage {
	if rn.cfg.itemsAPI() {
		return summarizeItems(level, res, rn.cfg.SLO)
	}
	return summarize(level, res, rn.cfg.SLO)
}

// meetsSLOItems: p95 E2E within slo.e2e_ms and at most 1% errors (meetsSLO uses it for items stages).
func meetsSLOItems(s *Stage, slo SLO) bool {
	return s.E2E != nil && float64(s.Errors) <= 0.01*float64(s.Requests) && s.E2E.P95 <= slo.E2Ems
}

// ---------------------------------------------------------------- CLI table and capacity

// printItemsStages is the stage table of "ibench run" for embeddings / rerank.
func printItemsStages(w io.Writer, r *Run) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "seviye\tistek/s\töğe/s\tgiriş tok/s\tE2E p50\tE2E p95\tE2E p99\tgoodput\thata\t")
	rec := recommend(r)
	for _, s := range r.Stages {
		if s.E2E == nil || s.ItemsPerS == nil {
			fmt.Fprintf(tw, "%g\t-\t-\t-\t-\t-\t-\t-\t%d\t\n", s.Level, s.Errors)
			continue
		}
		mark := ""
		if rec != nil && rec.Level == s.Level {
			mark = " ← SLO içi en yüksek"
		}
		fmt.Fprintf(tw, "%g\t%.2f\t%.1f\t%.0f\t%.0f\t%.0f\t%.0f\t%.0f%%\t%d\t%s\n", s.Level, s.ReqPerS, *s.ItemsPerS, s.InTokPerS,
			s.E2E.P50, s.E2E.P95, s.E2E.P99, s.GoodputPct, s.Errors, mark)
	}
	tw.Flush()
	printSearch(w, r)
}

// itemsCapacity: items/s at the SLO capacity and the highest items/s of any level (nil when none).
func itemsCapacity(r *Run) (rec, peak *float64) {
	if s := recommend(r); s != nil && s.ItemsPerS != nil {
		rec = pf(*s.ItemsPerS)
	}
	var vals []float64
	for _, s := range r.Stages {
		if s.ItemsPerS != nil {
			vals = append(vals, *s.ItemsPerS)
		}
	}
	if len(vals) > 0 {
		sort.Float64s(vals)
		peak = pf(vals[len(vals)-1])
	}
	return
}
