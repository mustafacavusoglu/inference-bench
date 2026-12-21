package main

// Request-level workload options: extra_body, a weighted model / LoRA mix, tool calling and generated
// images for VLMs. engine.go calls the hooks: validateWorkload (validate), initWorkload (after /v1/models),
// shapeBody (send), addImages (withNonce) and workloadStage (after summarize).

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// ModelWeight is one entry of config.models: requests go to Name with probability Weight / sum of weights.
type ModelWeight struct {
	Name   string  `json:"name"`
	Weight float64 `json:"weight,omitempty"` // 0 or missing = 1
}

// ImageCfg (dataset.images) adds Count generated PNG images to every user message.
type ImageCfg struct {
	Count  int `json:"count"`
	Width  int `json:"width,omitempty"`  // 0 = 512
	Height int `json:"height,omitempty"` // 0 = 512
}

// ModelStat is one model of stages[].by_model.
type ModelStat struct {
	Model    string `json:"model"`
	Requests int    `json:"requests"`
	OK       int    `json:"ok"`
	Errors   int    `json:"errors"`
	TTFT     *Dist  `json:"ttft"`
	TPOT     *Dist  `json:"tpot"`
}

const (
	maxExtraBody  = 16 << 10
	maxTools      = 64 << 10
	maxToolChoice = 4 << 10
	maxModels     = 32
	maxImages     = 8
	maxImageSide  = 2048
)

// reservedBody are the request fields ibench itself sets; extra_body may not override them.
// n / best_of would make the server generate several answers per request, max_completion_tokens overrides max_tokens.
var reservedBody = []string{"model", "messages", "stream", "stream_options", "max_tokens", "min_tokens", "ignore_eos", "n", "best_of", "max_completion_tokens"}

// secretKey: extra_body is stored in the run file and shown in the report, so no credentials there.
var secretKey = regexp.MustCompile(`(?i)(^|_)(api_?key|token|secret|password|authorization)$`)

func validateWorkload(c Config) error {
	var bad []string
	for _, k := range reservedBody {
		if _, ok := c.ExtraBody[k]; ok {
			bad = append(bad, k)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("extra_body ibench'in yönettiği alanları değiştiremez: %s (yasak alanlar: %s)", strings.Join(bad, ", "), strings.Join(reservedBody, ", "))
	}
	if b, _ := json.Marshal(c.ExtraBody); len(b) > maxExtraBody {
		return fmt.Errorf("extra_body en fazla %d KB olmalı", maxExtraBody>>10)
	}
	if len(c.Models) > 0 {
		if c.Model != "" {
			return errors.New("model ve models birlikte kullanılamaz; birini seçin")
		}
		if len(c.Models) > maxModels {
			return fmt.Errorf("models en fazla %d model olmalı", maxModels)
		}
		seen := map[string]bool{}
		for _, m := range c.Models {
			switch {
			case strings.TrimSpace(m.Name) == "" || len(m.Name) > 200:
				return errors.New("models: her modelin 1-200 karakterlik bir adı (name) olmalı")
			case m.Weight < 0 || m.Weight > 1e6:
				return fmt.Errorf("models: %q ağırlığı 0-1000000 olmalı", m.Name)
			case seen[m.Name]:
				return fmt.Errorf("models: %q iki kez yazılmış", m.Name)
			}
			seen[m.Name] = true
		}
	}
	for k := range c.ExtraBody {
		if secretKey.MatchString(k) {
			return fmt.Errorf("extra_body.%s: gizli bilgi extra_body'ye yazılmaz (run dosyasında ve raporda görünür); endpoint.api_key veya endpoint.headers kullanın", k)
		}
	}
	if len(c.Tools) > 0 {
		var arr []map[string]any
		if len(c.Tools) > maxTools {
			return fmt.Errorf("tools en fazla %d KB olmalı", maxTools>>10)
		}
		if json.Unmarshal(c.Tools, &arr) != nil || len(arr) == 0 {
			return errors.New("tools boş olmayan, nesnelerden oluşan bir JSON dizisi olmalı (OpenAI tools biçimi)")
		}
	}
	if len(c.ToolChoice) > 0 && (len(c.Tools) == 0 || len(c.ToolChoice) > maxToolChoice) {
		return fmt.Errorf("tool_choice için tools gerekli ve tool_choice en fazla %d KB olmalı", maxToolChoice>>10)
	}
	if im := c.Dataset.Images; im != nil {
		if im.Count < 1 || im.Count > maxImages {
			return fmt.Errorf("dataset.images.count 1-%d olmalı", maxImages)
		}
		for _, v := range []int{im.Width, im.Height} {
			if v != 0 && (v < 16 || v > maxImageSide) {
				return fmt.Errorf("dataset.images width/height 16-%d piksel olmalı", maxImageSide)
			}
		}
		// ponytail: every request gets new images (a reused image would hit vLLM's multimodal cache); encoding
		// costs ~6 ms per megapixel, so cap the pixels per request instead of pooling images.
		if px := im.Count * cmp.Or(im.Width, 512) * cmp.Or(im.Height, 512); px > 4<<20 {
			return errors.New("dataset.images: istek başına toplam piksel (count × width × height) en fazla 4 194 304 olabilir (ör. 4 × 1024², 1 × 2048²)")
		}
	}
	return nil
}

// workloadState is the model picker of a run (Runner.wl).
type workloadState struct {
	mu  sync.Mutex
	rnd *rand.Rand
	cum []float64 // cumulative weights of config.models; nil = no mix
}

func newModelPicker(ms []ModelWeight, seed int64) *workloadState {
	w := &workloadState{rnd: rand.New(rand.NewSource(seed))}
	tot := 0.0
	for _, m := range ms {
		tot += cmp.Or(m.Weight, 1)
		w.cum = append(w.cum, tot)
	}
	return w
}

// pick returns the index of the next model, by weight. Safe for concurrent senders.
func (w *workloadState) pick() int {
	w.mu.Lock()
	x := w.rnd.Float64() * w.cum[len(w.cum)-1]
	w.mu.Unlock()
	for i, c := range w.cum {
		if x < c {
			return i
		}
	}
	return len(w.cum) - 1
}

// initWorkload sets up the model mix after /v1/models: the first mix model is the run's model, and every
// name that the server does not list gives a warning (vLLM lists loaded LoRA adapters there).
func (rn *Runner) initWorkload(available []string, seed int64) {
	ms := rn.cfg.Models
	if len(ms) == 0 {
		return
	}
	rn.model = ms[0].Name
	rn.wl = newModelPicker(ms, seed)
	var missing []string
	for _, m := range ms {
		if !slices.Contains(available, m.Name) {
			missing = append(missing, m.Name)
		}
	}
	if len(missing) > 0 {
		rn.warn(fmt.Sprintf("models: %s /v1/models listesinde yok; bu modellere giden istekler büyük olasılıkla HTTP 404 ile başarısız olur "+
			"(LoRA adaptörü yüklü mü? vLLM --lora-modules / --enable-lora)", strings.Join(missing, ", ")))
	}
}

// shapeBody adds extra_body, tools and the mixed model to one chat request body and returns its model.
func (rn *Runner) shapeBody(body map[string]any) string {
	for k, v := range rn.cfg.ExtraBody { // validateWorkload keeps the fields ibench sets out
		body[k] = v
	}
	if len(rn.cfg.Tools) > 0 {
		body["tools"] = rn.cfg.Tools
		if len(rn.cfg.ToolChoice) > 0 {
			body["tool_choice"] = rn.cfg.ToolChoice
		}
	}
	if rn.wl != nil {
		body["model"] = rn.cfg.Models[rn.wl.pick()].Name
	}
	m, _ := body["model"].(string)
	return m
}

// addImages turns every text user message into content parts: the text, then dataset.images.count
// generated PNG images. Calibration does not call it, so tokens/word stays a text-only number.
func (rn *Runner) addImages(msgs []Message) []Message {
	im := rn.cfg.Dataset.Images
	if im == nil {
		return msgs
	}
	for i, m := range msgs {
		text, ok := m.Content.(string)
		if !ok || m.Role != "user" {
			continue
		}
		parts := []any{map[string]any{"type": "text", "text": text}}
		for range im.Count {
			url := pngDataURL(rn.rnd, cmp.Or(im.Width, 512), cmp.Or(im.Height, 512))
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}})
		}
		msgs[i].Content = parts
	}
	return msgs
}

// pngDataURL draws a grid of random colour blocks (unique per request, small after PNG compression).
func pngDataURL(r *rand.Rand, w, h int) string {
	const block = 32
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y += block {
		for x := 0; x < w; x += block {
			c := color.RGBA{uint8(r.Intn(256)), uint8(r.Intn(256)), uint8(r.Intn(256)), 255}
			draw.Draw(img, image.Rect(x, y, x+block, y+block), &image.Uniform{c}, image.Point{}, draw.Src)
		}
	}
	var buf bytes.Buffer
	(&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img)
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// workloadStage adds stages[].tool_call_pct (with tools) and stages[].by_model (with models) to a stage.
func workloadStage(cfg Config, s *Stage, res []Result) {
	if len(cfg.Tools) > 0 || cfg.ExtraBody["tools"] != nil {
		n, tc := 0, 0
		for _, r := range res {
			if r.OK && !r.Warm {
				n++
				if r.ToolCall {
					tc++
				}
			}
		}
		if n > 0 {
			s.ToolCallPct = ptr(round(float64(tc)/float64(n)*100, 1))
		}
	}
	for _, m := range cfg.Models {
		var sub []Result
		for _, r := range res {
			if r.Model == m.Name {
				sub = append(sub, r)
			}
		}
		ms := summarize(s.Level, sub, cfg.SLO)
		s.ByModel = append(s.ByModel, ModelStat{Model: m.Name, Requests: ms.Requests, OK: ms.OK, Errors: ms.Errors, TTFT: ms.TTFT, TPOT: ms.TPOT})
	}
}
