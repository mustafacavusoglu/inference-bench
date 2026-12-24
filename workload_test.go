package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"math"
	"math/rand"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWorkloadValidate(t *testing.T) {
	base := `{"endpoint":{"type":"url","url":"http://x"},%s}`
	cfg := func(extra string) error {
		_, err := parseConfig([]byte(strings.Replace(base, "%s", extra, 1)))
		return err
	}
	if err := cfg(`"extra_body":{"chat_template_kwargs":{"enable_thinking":false},"top_p":0.9,"seed":1}`); err != nil {
		t.Fatal(err)
	}
	err := cfg(`"extra_body":{"max_tokens":5,"stream":false,"top_k":3}`)
	if err == nil || !strings.Contains(err.Error(), "stream, max_tokens") || !strings.Contains(err.Error(), "yasak alanlar") {
		t.Fatal("forbidden keys must be listed:", err)
	}
	if err := cfg(`"extra_body":{"x":"` + strings.Repeat("a", maxExtraBody) + `"}`); err == nil {
		t.Fatal("extra_body size limit")
	}
	for _, bad := range []string{
		`"model":"a","models":[{"name":"b"}]`, `"models":[{"name":"a"},{"name":"a"}]`, `"models":[{"name":" "}]`,
		`"models":[{"name":"a","weight":-1}]`, `"tools":{"type":"function"}`, `"tools":[]`, `"tool_choice":"auto"`,
		`"dataset":{"images":{"count":0}}`, `"dataset":{"images":{"count":1,"width":4096}}`,
	} {
		if cfg(bad) == nil {
			t.Fatal("must be rejected:", bad)
		}
	}
	b, _ := os.ReadFile("tools.example.json")
	if err := cfg(`"tools":` + string(b) + `,"tool_choice":"auto","models":[{"name":"base","weight":3},{"name":"sql-lora"}]`); err != nil {
		t.Fatal("tools.example.json / models:", err)
	}
	if err := cfg(`"endpoint":{"type":"litellm","url":"http://x"},"models":[{"name":"a"}]`); err != nil {
		t.Fatal("litellm with a model mix needs no model:", err)
	}
}

func TestModelMixDistribution(t *testing.T) {
	ms := []ModelWeight{{Name: "base", Weight: 3}, {Name: "sql-lora"}, {Name: "x", Weight: 4}}
	a, b := newModelPicker(ms, 42), newModelPicker(ms, 42)
	n, count := 40000, make([]int, 3)
	for range n {
		i := a.pick()
		if i != b.pick() {
			t.Fatal("same seed must give the same sequence")
		}
		count[i]++
	}
	for i, want := range []float64{3.0 / 8, 1.0 / 8, 4.0 / 8} {
		if got := float64(count[i]) / float64(n); math.Abs(got-want) > 0.015 {
			t.Fatalf("model %d share %.3f, want %.3f", i, got, want)
		}
	}
}

func TestWorkloadStage(t *testing.T) {
	t0 := time.Now()
	res := func(model string, ok, tool, warm bool, ttft time.Duration) Result {
		r := Result{OK: ok, Warm: warm, Model: model, ToolCall: tool, Start: t0, Arrival: t0, First: t0.Add(ttft), Last: t0.Add(ttft + 90*time.Millisecond), Out: 10, In: 50}
		if !ok {
			r.Err = "HTTP 404"
		}
		return r
	}
	rs := []Result{res("a", true, true, false, 100*time.Millisecond), res("a", true, false, false, 300*time.Millisecond),
		res("b", true, true, false, 50*time.Millisecond), res("b", false, false, false, 0), res("a", true, false, true, 0)}
	cfg := Config{Models: []ModelWeight{{Name: "a"}, {Name: "b"}}, Tools: json.RawMessage(`[{}]`), SLO: SLO{TTFTms: 1000, TPOTms: 100}}
	s := summarize(1, rs, cfg.SLO)
	workloadStage(cfg, &s, rs)
	if s.ToolCallPct == nil || *s.ToolCallPct != 66.7 { // 2 of 3 measured OK requests
		t.Fatal("tool_call_pct", s.ToolCallPct)
	}
	a, b := s.ByModel[0], s.ByModel[1]
	if a.Model != "a" || a.Requests != 2 || a.OK != 2 || a.TTFT.P50 != 200 || b.Requests != 2 || b.Errors != 1 || b.TTFT.P95 != 50 || a.TPOT.P50 != 10 {
		t.Fatalf("by_model %+v %+v", a, b)
	}
	s2 := summarize(1, rs, cfg.SLO)
	workloadStage(Config{}, &s2, rs)
	if s2.ToolCallPct != nil || s2.ByModel != nil {
		t.Fatal("no tools/models: no fields")
	}
}

func TestImagePayload(t *testing.T) {
	rn := &Runner{cfg: Config{Dataset: DatasetCfg{Images: &ImageCfg{Count: 2, Width: 512, Height: 256}}}, rnd: rand.New(rand.NewSource(1)), nrnd: rand.New(rand.NewSource(2)), vocab: []string{"w"}}
	msgs := rn.withNonce([]Message{{"system", "s"}, {"user", "hello"}})
	if msgs[0].Content != "s" {
		t.Fatal("system message changed")
	}
	parts := msgs[1].Content.([]any)
	if len(parts) != 3 || !strings.HasSuffix(parts[0].(map[string]any)["text"].(string), "hello") {
		t.Fatal("parts", parts)
	}
	b, _ := json.Marshal(parts[1])
	var p struct {
		Type     string `json:"type"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	json.Unmarshal(b, &p)
	data, ok := strings.CutPrefix(p.ImageURL.URL, "data:image/png;base64,")
	if p.Type != "image_url" || !ok || len(p.ImageURL.URL) > 64<<10 {
		t.Fatalf("image part %s… (%d bytes)", p.ImageURL.URL[:min(40, len(p.ImageURL.URL))], len(p.ImageURL.URL))
	}
	raw, _ := base64.StdEncoding.DecodeString(data)
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil || img.Bounds().Dx() != 512 || img.Bounds().Dy() != 256 {
		t.Fatal("png", err)
	}
	if parts[1].(map[string]any)["image_url"].(map[string]string)["url"] == parts[2].(map[string]any)["image_url"].(map[string]string)["url"] {
		t.Fatal("images must differ")
	}
	if big := pngDataURL(rand.New(rand.NewSource(1)), maxImageSide, maxImageSide); len(big) > 1<<20 {
		t.Fatal("largest image too big", len(big))
	}
}

// End to end against the mock: extra_body reaches the server, the mix routes by model, tool calls and images.
func TestWorkloadEndToEndMock(t *testing.T) {
	m := newMock("mock-model", 0.3)
	m.loras = []string{"sql-lora"}
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	r := runAgainst(t, srv.URL, `{"endpoint":{"type":"url","url":"%s"},"seed":7,
		"models":[{"name":"mock-model","weight":3},{"name":"sql-lora","weight":1},{"name":"ghost-lora","weight":0.5}],
		"extra_body":{"chat_template_kwargs":{"enable_thinking":false},"top_p":0.9},
		"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":"auto",
		"dataset":{"input_tokens":50,"output_tokens":6,"images":{"count":1,"width":64,"height":64}},
		"load":{"levels":[4],"requests_per_stage":40,"warmup":0},"prometheus":{"enabled":false},"local_gpu":false}`)
	m.mu.Lock()
	last, seen := string(m.lastBody), m.byModel
	m.mu.Unlock()
	if !strings.Contains(last, `"chat_template_kwargs":{"enable_thinking":false}`) || !strings.Contains(last, `"tool_choice":"auto"`) ||
		!strings.Contains(last, `data:image/png;base64,`) {
		t.Fatal("request body:", last[:min(300, len(last))])
	}
	if seen["mock-model"] < seen["sql-lora"] || seen["sql-lora"] == 0 || seen["ghost-lora"] == 0 {
		t.Fatal("model routing", seen)
	}
	if !strings.Contains(strings.Join(r.Warnings, "\n"), "ghost-lora /v1/models listesinde yok") {
		t.Fatal("missing-model warning", r.Warnings)
	}
	s, total := r.Stages[0], 0
	for _, bm := range s.ByModel {
		total += bm.Requests
	}
	if len(s.ByModel) != 3 || total != s.Requests || s.ByModel[0].TTFT == nil {
		t.Fatalf("by_model %+v", s.ByModel)
	}
	if s.ToolCallPct == nil || *s.ToolCallPct != 100 || s.OutTokensMean != 6 {
		t.Fatal("tool calls", s.ToolCallPct, s.OutTokensMean)
	}
	if s.InTokensMean < 256 { // the mock counts 256 tokens per image
		t.Fatal("image tokens not counted", s.InTokensMean)
	}
	if html := string(renderReport([][]byte{r.JSON()})); !strings.Contains(html, `"by_model":[`) {
		t.Fatal("report")
	}
}
