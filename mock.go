package main

// Fake vLLM OpenAI server for demos and tests: streaming chat, batch-size slowdown,
// a scheduler queue (max_num_seqs / KV cache) and vLLM-style /metrics.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type mockServer struct {
	model  string
	loras  []string // extra model ids in /v1/models (LoRA adapters); requests to them are 25% slower
	speed  float64  // >1 = slower GPU
	maxSeq int
	kvCap  int

	mu               sync.Mutex
	cond             *sync.Cond
	running, waiting int
	kv               int
	pool             int                   // embeddings / rerank requests in flight
	hist             map[string][2]float64 // name -> sum, count
	byModel          map[string]int        // requests per "model" field
	lastBody         []byte                // the last chat request body, for tests
	// prefix cache: hash of a finished conversation (request messages + reply) -> its prompt tokens.
	// A request whose messages before the last one are such a conversation skips that part of the prefill.
	prefix              map[uint64]int
	prefixQ, prefixHits float64
}

func newMock(model string, speed float64) *mockServer {
	m := &mockServer{model: model, speed: speed, maxSeq: 32, kvCap: 60_000, hist: map[string][2]float64{}, byModel: map[string]int{}, prefix: map[uint64]int{}}
	m.cond = sync.NewCond(&m.mu)
	return m
}

func (m *mockServer) observe(name string, d time.Duration) {
	h := m.hist[name]
	m.hist[name] = [2]float64{h[0] + d.Seconds(), h[1] + 1}
}

func (m *mockServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		data := []any{map[string]any{"id": m.model, "max_model_len": 8192}}
		for _, l := range m.loras {
			data = append(data, map[string]any{"id": l, "parent": m.model})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	mux.HandleFunc("POST /v1/chat/completions", m.chat)
	mux.HandleFunc("POST /v1/embeddings", m.embeddings)
	mux.HandleFunc("POST /v1/rerank", m.rerank)
	mux.HandleFunc("POST /rerank", m.rerank)
	mux.HandleFunc("GET /metrics", m.metrics)
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"version":"0.0.0-mock"}`) })
	return mux
}

func (m *mockServer) chat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		MaxTokens  int             `json:"max_tokens"`
		IgnoreEOS  bool            `json:"ignore_eos"`
		Tools      json.RawMessage `json:"tools"`
		ToolChoice json.RawMessage `json:"tool_choice"`
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err := json.Unmarshal(raw, &body); err != nil || body.MaxTokens < 1 {
		http.Error(w, `{"error":"bad request"}`, 400)
		return
	}
	words, images := 0, 0
	h := fnv.New64a()
	var prev uint64 // hash of every message but the last
	for i, msg := range body.Messages {
		if i == len(body.Messages)-1 {
			prev = h.Sum64()
		}
		fmt.Fprintf(h, "%s\x00%s\x01", msg.Role, msg.Content)
		var text string
		var parts []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		switch {
		case json.Unmarshal(msg.Content, &text) == nil:
			words += len(strings.Fields(text))
		case json.Unmarshal(msg.Content, &parts) == nil:
			for _, p := range parts {
				words += len(strings.Fields(p.Text))
				if p.Type == "image_url" && strings.HasPrefix(p.ImageURL.URL, "data:image/") {
					images++
				}
			}
		default:
			http.Error(w, `{"error":"bad content"}`, 400)
			return
		}
	}
	pTok := int(float64(words)*1.3) + 10 + 256*images // ~256 vision tokens per image
	n := body.MaxTokens
	if !body.IgnoreEOS {
		n = max(1, n/2)
	}
	speed := m.speed
	if body.Model != m.model && body.Model != "" {
		speed *= 1.25 // a LoRA adapter costs a little extra
	}
	tools := len(body.Tools) > 0 && string(body.Tools) != "null" && string(body.ToolChoice) != `"none"`
	reply, _ := json.Marshal(strings.Repeat("tok ", n)) // hashed like the next turn will send it back
	fmt.Fprintf(h, "assistant\x00%s\x01", reply)
	m.mu.Lock()
	m.byModel[body.Model]++
	m.lastBody = raw
	cached := 0
	if len(body.Messages) > 1 {
		cached = min(m.prefix[prev], pTok)
	}
	m.prefixQ += float64(pTok)
	m.prefixHits += float64(cached)
	m.mu.Unlock()
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")

	t0 := time.Now()
	m.mu.Lock()
	m.waiting++
	for m.running >= m.maxSeq || m.kv+pTok+n > m.kvCap {
		m.cond.Wait()
	}
	m.waiting--
	m.running++
	m.kv += pTok + n
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.running--
		m.kv -= pTok + n
		m.cond.Broadcast()
		m.mu.Unlock()
	}()
	tq := time.Now()
	step := func(base float64) time.Duration { // slows down as the batch grows, like a real GPU
		m.mu.Lock()
		f := 1 + float64(m.running)/8
		m.mu.Unlock()
		return time.Duration(speed * base * f * float64(time.Second))
	}
	time.Sleep(step(0.00005 * float64(pTok-cached))) // prefill of the part not in the prefix cache
	tp := time.Now()
	for i := 0; i < n; i++ {
		if i > 0 {
			time.Sleep(step(0.004)) // decode
		}
		if r.Context().Err() != nil {
			return
		}
		delta := `{"content":"tok "}`
		switch {
		case tools && i == 0:
			delta = `{"tool_calls":[{"index":0,"id":"call_mock","type":"function","function":{"name":"mock_tool","arguments":""}}]}`
		case tools:
			delta = `{"tool_calls":[{"index":0,"function":{"arguments":"x"}}]}`
		}
		fmt.Fprintf(w, `data: {"id":"chatcmpl-mock","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":%s,"finish_reason":null}]}`+"\n\n", cmp.Or(body.Model, m.model), delta)
		if flusher != nil {
			flusher.Flush()
		}
	}
	m.mu.Lock()                 // cache the conversation before the client can send its next turn
	if len(m.prefix) > 50_000 { // ponytail: whole-cache reset instead of LRU; enough for a mock
		clear(m.prefix)
	}
	m.prefix[h.Sum64()] = pTok
	m.mu.Unlock()
	fmt.Fprintf(w, `data: {"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`+"\n\ndata: [DONE]\n\n", pTok, n)
	te := time.Now()
	m.mu.Lock()
	m.observe("request_queue_time_seconds", tq.Sub(t0))
	m.observe("request_prefill_time_seconds", tp.Sub(tq))
	m.observe("request_decode_time_seconds", te.Sub(tp))
	m.observe("time_to_first_token_seconds", tp.Sub(t0))
	m.observe("e2e_request_latency_seconds", te.Sub(t0))
	m.mu.Unlock()
}

func (m *mockServer) metrics(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lab := fmt.Sprintf(`{model_name=%q}`, m.model)
	fmt.Fprintf(w, "vllm:cache_config_info{block_size=\"16\",num_gpu_blocks=\"%d\",gpu_memory_utilization=\"0.9\",engine=\"0\"} 1\n", m.kvCap/16)
	fmt.Fprintf(w, "vllm:num_requests_running%s %d\nvllm:num_requests_waiting%s %d\nvllm:kv_cache_usage_perc%s %g\n",
		lab, m.running, lab, m.waiting, lab, float64(m.kv)/float64(m.kvCap))
	fmt.Fprintf(w, "vllm:prefix_cache_queries_total%s %g\nvllm:prefix_cache_hits_total%s %g\n", lab, m.prefixQ, lab, m.prefixHits)
	for name, h := range m.hist {
		fmt.Fprintf(w, "vllm:%s_sum%s %g\nvllm:%s_count%s %g\n", name, lab, h[0], name, lab, h[1])
	}
}
