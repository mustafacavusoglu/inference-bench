package main

// Mock endpoints for api "embeddings" and "rerank" (see embed.go); registered in mock.go handler().

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// pooled simulates the compute of one request: a base cost plus a cost per token, stretched by the
// requests in flight (the mock's GPU is shared), so latency grows with batch size and with load.
func (m *mockServer) pooled(tokens int) {
	m.mu.Lock()
	m.pool++
	f := 1 + float64(m.pool)/4
	m.mu.Unlock()
	time.Sleep(time.Duration(m.speed * f * (0.003 + 0.00002*float64(tokens)) * float64(time.Second)))
	m.mu.Lock()
	m.pool--
	m.mu.Unlock()
}

func mockTokens(texts ...string) (n int) {
	for _, t := range texts {
		n += int(float64(len(strings.Fields(t)))*1.3) + 2
	}
	return
}

// POST /v1/embeddings {model, input: string | [string]}
func (m *mockServer) embeddings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Input json.RawMessage `json:"input"`
	}
	var texts []string
	err := json.NewDecoder(r.Body).Decode(&body)
	if err == nil && json.Unmarshal(body.Input, &texts) != nil { // "input" may be one string
		var one string
		if err = json.Unmarshal(body.Input, &one); err == nil {
			texts = []string{one}
		}
	}
	if err != nil || len(texts) == 0 {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	tok := mockTokens(texts...)
	m.pooled(tok)
	data := make([]any, len(texts))
	for i := range texts {
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": []float64{0.1, -0.2, 0.3, 0.4, -0.5, 0.6, 0.7, -0.8}}
	}
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "model": m.model, "data": data,
		"usage": map[string]int{"prompt_tokens": tok, "total_tokens": tok}})
}

// POST /v1/rerank and /rerank {model, query, documents: [string]}
func (m *mockServer) rerank(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string   `json:"query"`
		Documents []string `json:"documents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Query == "" || len(body.Documents) == 0 {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	tok := mockTokens(body.Documents...) + len(body.Documents)*mockTokens(body.Query) // every document is scored with the query
	m.pooled(tok)
	res := make([]any, len(body.Documents))
	for i := range body.Documents {
		res[i] = map[string]any{"index": i, "relevance_score": 1 / float64(i+1), "document": map[string]string{"text": body.Documents[i]}}
	}
	json.NewEncoder(w).Encode(map[string]any{"id": "rerank-mock", "model": m.model, "usage": map[string]int{"total_tokens": tok}, "results": res})
}
