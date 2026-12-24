package main

// Benchmark engine: config, endpoint resolution, prompts, load generation,
// vLLM /metrics + DCGM scraping and statistics.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const thanos = "https://thanos-querier.openshift-monitoring.svc.cluster.local:9091"

var kubeAPI = "https://kubernetes.default.svc" // var so tests can use a fake API server

var saDir = "/var/run/secrets/kubernetes.io/serviceaccount" // var so tests can use a fake token

var dnsName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// ---------------------------------------------------------------- config

type Endpoint struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	Port       int    `json:"port"`
	Scheme     string `json:"scheme"`
	APIKey     string `json:"api_key,omitempty"`
	VerifyTLS  bool   `json:"verify_tls"`
	MetricsURL string `json:"metrics_url"`
	// Headers are sent with every request to the endpoint (/v1/models, /metrics, chat completions).
	// A header here wins over the Authorization header made from api_key. "Host" sets the request host.
	// Values are never persisted: the run file keeps only the header names.
	Headers map[string]string `json:"headers,omitempty"`
}

type DatasetCfg struct {
	Type               string  `json:"type"`
	CustomName         string  `json:"custom_name"`
	InputTokens        int     `json:"input_tokens"`
	InputStd           float64 `json:"input_std"`
	OutputTokens       int     `json:"output_tokens"`
	OutputStd          float64 `json:"output_std"`
	SharedPrefixTokens int     `json:"shared_prefix_tokens"`
	// Images adds generated PNG images to every user message, for VLMs (workload.go).
	Images *ImageCfg `json:"images,omitempty"`

	// multiturn (session.go): turns per session and the user pause between turns
	Turns       int     `json:"turns,omitempty"`
	ThinkTimeMs float64 `json:"think_time_ms,omitempty"`
	// InputTokensSweep makes one run per input length (inputsweep.go); parseMulti removes it
	InputTokensSweep []int `json:"input_tokens_sweep,omitempty"`
	// api "embeddings": texts per request. api "rerank": documents per request (embed.go).
	BatchSize int `json:"batch_size,omitempty"`
	Documents int `json:"documents,omitempty"`
}

type LoadCfg struct {
	Mode             string    `json:"mode"`
	Levels           []float64 `json:"levels"`
	RequestsPerStage int       `json:"requests_per_stage"`
	MaxConcurrency   int       `json:"max_concurrency"`
	Burstiness       float64   `json:"burstiness"`
	Warmup           int       `json:"warmup"`
	TimeoutS         float64   `json:"timeout_s"`

	// Search replaces levels: find the highest level that meets the SLO (search.go).
	Search *SearchCfg `json:"search,omitempty"`
	// MinDurationS keeps a stage sending until it has also run this long, so Prometheus/DCGM (scraped
	// every 15–30 s) has samples in every stage. 0 = the stage ends after requests_per_stage.
	MinDurationS float64 `json:"min_duration_s,omitempty"`
}

type SLO struct {
	TTFTms float64 `json:"ttft_ms"`
	TPOTms float64 `json:"tpot_ms"`
	// E2Ems replaces TTFT/TPOT for api embeddings/rerank: p95 end-to-end time (embed.go).
	E2Ems float64 `json:"e2e_ms,omitempty"`
}

type PromCfg struct {
	Enabled     bool   `json:"enabled"`
	URL         string `json:"url"`
	GPUSelector string `json:"gpu_selector"`
	// Token is the bearer token for a custom URL. Only "ibench run" sets it (IBENCH_PROM_TOKEN); never in JSON.
	Token string `json:"-"`
}

type Config struct {
	Name       string     `json:"name"`
	Endpoint   Endpoint   `json:"endpoint"`
	Model      string     `json:"model"`
	Dataset    DatasetCfg `json:"dataset"`
	Load       LoadCfg    `json:"load"`
	IgnoreEOS  bool       `json:"ignore_eos"`
	SLO        SLO        `json:"slo"`
	Prometheus PromCfg    `json:"prometheus"`
	// LocalGPU samples nvidia-smi on the machine running ibench when Prometheus/DCGM is not available.
	LocalGPU bool `json:"local_gpu"`
	// Seed fixes the random prompts and arrival times; 0 = a new seed per run (written to resolved.seed).
	Seed int64 `json:"seed,omitempty"`
	// Labels describe the setup of this run (gpu, node_arch, quant, tp, ...); shown in reports and the run list.
	Labels map[string]string `json:"labels,omitempty"`
	// GPUs is the GPU count of the measured replica when DCGM / nvidia-smi gives none; used by the capacity plan (capacity.go).
	GPUs int `json:"gpus,omitempty"`
	// Plan asks for a capacity plan (replicas, GPUs, cost) for a target load; see capacity.go.
	Plan *PlanCfg `json:"plan,omitempty"`
	// Request-level workload options (workload.go): extra fields merged into every chat request, a weighted
	// model / LoRA mix instead of model, and an OpenAI tools array with tool_choice.
	ExtraBody  map[string]any  `json:"extra_body,omitempty"`
	Models     []ModelWeight   `json:"models,omitempty"`
	Tools      json.RawMessage `json:"tools,omitempty"`
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
	// API: "chat" (default, streaming chat completions) | "embeddings" | "rerank" (embed.go).
	API string `json:"api,omitempty"`
}

// parseConfig unmarshals over defaults, so omitted fields keep sensible values.
func parseConfig(b []byte) (Config, error) {
	c := Config{
		Endpoint:   Endpoint{Port: 8080, Scheme: "http", VerifyTLS: true},
		Dataset:    DatasetCfg{Type: "synthetic", InputTokens: 512, OutputTokens: 256},
		Load:       LoadCfg{Mode: "concurrency", RequestsPerStage: 100, MaxConcurrency: 256, Burstiness: 1, Warmup: 4, TimeoutS: 300},
		IgnoreEOS:  true,
		SLO:        SLO{TTFTms: 2000, TPOTms: 100},
		Prometheus: PromCfg{Enabled: true},
		LocalGPU:   true,
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("config JSON: %w", err)
	}
	if c.Dataset.Type == "multiturn" && c.Dataset.Turns == 0 {
		c.Dataset.Turns = 4
	}
	if c.Load.Levels == nil && c.Load.Search == nil {
		c.Load.Levels = []float64{1, 2, 4, 8, 16, 32, 64}
	}
	if sc := c.Load.Search; sc != nil {
		if sc.Min == 0 {
			sc.Min = 1
		}
		if sc.Max == 0 {
			sc.Max = math.Max(256, sc.Min)
		}
		if sc.MaxSteps == 0 {
			sc.MaxSteps = 8
		}
	}
	c.applyAPIDefaults()
	if c.Endpoint.Type == "service" || c.Endpoint.Type == "route" {
		c.Endpoint.URL = "" // found by name: a leftover url is not used, and must not be stored or shown as the target
	}
	return c, c.validate()
}

func (c Config) validate() error {
	in := func(v string, ok ...string) bool {
		for _, o := range ok {
			if v == o {
				return true
			}
		}
		return false
	}
	d, l := c.Dataset, c.Load
	switch {
	case !in(c.Endpoint.Type, "litellm", "service", "route", "pod", "url"):
		return errors.New("endpoint.type: litellm | service | route | pod | url")
	case c.Endpoint.Type == "litellm" && c.Model == "" && len(c.Models) == 0:
		return errors.New("LiteLLM için model adı gerekli")
	case c.Endpoint.Port < 1 || c.Endpoint.Port > 65535:
		return errors.New("endpoint.port 1-65535 olmalı")
	case !in(c.Endpoint.Scheme, "http", "https"):
		return errors.New("endpoint.scheme: http | https")
	case len(c.Name) > 100:
		return errors.New("name en fazla 100 karakter")
	case !in(d.Type, "synthetic", "sharegpt", "custom", "multiturn"):
		return errors.New("dataset.type: synthetic | sharegpt | custom | multiturn")
	case d.InputTokens < 1 || d.InputTokens > 1_000_000 || d.OutputTokens < 1 || d.OutputTokens > 131_072:
		return errors.New("token sayıları aralık dışında")
	case d.InputStd < 0 || d.OutputStd < 0 || d.SharedPrefixTokens < 0 || d.SharedPrefixTokens > 1_000_000:
		return errors.New("sapma/önek negatif olamaz")
	case !in(l.Mode, "concurrency", "rate"):
		return errors.New("load.mode: concurrency | rate")
	case l.Levels != nil && l.Search != nil:
		return errors.New("load.levels ve load.search birlikte kullanılamaz; birini seçin")
	case l.Search == nil && (len(l.Levels) < 1 || len(l.Levels) > 50):
		return errors.New("1-50 arası seviye girin")
	case l.Search != nil && (l.Search.Min <= 0 || l.Search.Max < l.Search.Min || l.Search.Max > 4096):
		return errors.New("load.search: 0 < min ≤ max ≤ 4096 olmalı")
	case l.Search != nil && (l.Search.MaxSteps < 1 || l.Search.MaxSteps > 50):
		return errors.New("load.search.max_steps 1-50 olmalı")
	case l.MinDurationS < 0 || l.MinDurationS > 3600:
		return errors.New("min_duration_s 0-3600 olmalı")
	case l.RequestsPerStage < 1 || l.RequestsPerStage > 100_000:
		return errors.New("requests_per_stage 1-100000 olmalı")
	case l.MaxConcurrency < 1 || l.MaxConcurrency > 4096:
		return errors.New("max_concurrency 1-4096 olmalı")
	case l.Burstiness <= 0 || l.Burstiness > 100 || l.Warmup < 0 || l.Warmup > 512:
		return errors.New("burstiness (0,100], warmup 0-512 olmalı")
	case l.TimeoutS <= 0 || l.TimeoutS > 3600:
		return errors.New("timeout_s (0,3600] olmalı")
	case c.SLO.TTFTms <= 0 || c.SLO.TPOTms <= 0:
		return errors.New("SLO değerleri pozitif olmalı")
	case strings.ContainsAny(c.Prometheus.GPUSelector, "{}"):
		return errors.New("gpu_selector süslü parantez içeremez")
	}
	if err := c.checkURLs(); err != nil {
		return err
	}
	if err := validateHeaders(c.Endpoint.Headers); err != nil {
		return err
	}
	if err := validateLabels(c.Labels); err != nil {
		return err
	}
	if err := validatePlan(c); err != nil {
		return err
	}
	if err := validateWorkload(c); err != nil {
		return err
	}
	if err := validateSession(c); err != nil {
		return err
	}
	if err := c.validateAPI(); err != nil {
		return err
	}
	for _, v := range l.Levels {
		if v <= 0 || v > 4096 {
			return errors.New("seviyeler 0 ile 4096 arasında olmalı")
		}
	}
	return nil
}

// ---------------------------------------------------------------- run document (JSON schema shared with the UI/report)

type Dist struct {
	Mean float64 `json:"mean"`
	Min  float64 `json:"min"`
	Max  float64 `json:"max"`
	P50  float64 `json:"p50"`
	P90  float64 `json:"p90"`
	P95  float64 `json:"p95"`
	P99  float64 `json:"p99"`
}

type ServerStats struct {
	QueueMs     *float64 `json:"queue_ms"`
	PrefillMs   *float64 `json:"prefill_ms"`
	DecodeMs    *float64 `json:"decode_ms"`
	TTFTms      *float64 `json:"ttft_ms"`
	E2Ems       *float64 `json:"e2e_ms"`
	PrefixHit   *float64 `json:"prefix_hit_pct"`
	prefixStage bool     // PrefixHit is of this stage (counters), not the server-wide gauge of old vLLM versions
	Preemptions *float64 `json:"preemptions"`
	KVMax       *float64 `json:"kv_cache_max_pct"`
	KVMean      *float64 `json:"kv_cache_mean_pct"`
	WaitingMax  *float64 `json:"waiting_max"`
	RunningMax  *float64 `json:"running_max"`
}

type GPUStats struct {
	UtilMean  float64  `json:"util_mean"`
	UtilMax   float64  `json:"util_max"`
	MemMaxGB  *float64 `json:"mem_used_gb_max"`
	PowerMean *float64 `json:"power_w_mean"`
}

type ErrCount struct {
	Error string `json:"error"`
	Count int    `json:"count"`
}

type Stage struct {
	Level         float64      `json:"level"`
	Requests      int          `json:"requests"`
	WarmupReqs    int          `json:"warmup_requests"` // first wave of a concurrency level: not in requests/latency, only its tokens in the window count for tok/s
	OK            int          `json:"ok"`
	Errors        int          `json:"errors"`
	ErrorSamples  []ErrCount   `json:"error_samples"`
	DurationS     float64      `json:"duration_s"`
	ReqPerS       float64      `json:"req_per_s"`
	OutTokPerS    float64      `json:"out_tok_per_s"`
	SteadyOutTokS *float64     `json:"steady_out_tok_per_s"`
	InTokPerS     float64      `json:"in_tok_per_s"`
	TotalTokPerS  float64      `json:"total_tok_per_s"`
	InTokensMean  float64      `json:"in_tokens_mean"`
	OutTokensMean float64      `json:"out_tokens_mean"`
	TTFT          *Dist        `json:"ttft"`
	TTFO          *Dist        `json:"ttfo"`
	TPOT          *Dist        `json:"tpot"`
	ITL           *Dist        `json:"itl"`
	E2E           *Dist        `json:"e2e"`
	Decode        *Dist        `json:"decode"`
	ClientQueue   *Dist        `json:"client_queue"`
	UserTokPerS   *float64     `json:"user_tok_per_s"`
	GoodputPct    float64      `json:"goodput_pct"`
	GoodputRPS    float64      `json:"goodput_rps"`
	Samples       [][]any      `json:"samples"`
	TStart        float64      `json:"t_start"`
	TEnd          float64      `json:"t_end"`
	Server        *ServerStats `json:"server"`
	GPU           *GPUStats    `json:"gpu"`
	Client        *ClientStats `json:"client"`     // load generator health during this stage
	NetworkMs     *float64     `json:"network_ms"` // client TTFT mean - server TTFT mean (>= 0); null without server TTFT
	sendTTFT      float64      // mean TTFT counted from the real send (not the scheduled arrival)
	winS          float64      // measured window in seconds, not rounded (duration_s)
	winStart      time.Time    // start of that window
	winEnd        time.Time
	ByModel       []ModelStat `json:"by_model,omitempty"`      // config.models: per-model breakdown (workload.go)
	ToolCallPct   *float64    `json:"tool_call_pct,omitempty"` // with tools: % of OK requests whose answer had tool_calls
	ByTurn        []TurnStats `json:"by_turn,omitempty"`       // multiturn only: one entry per turn of the session
	// ItemsPerS: texts (embeddings) or documents (rerank) per second; set only by api embeddings/rerank,
	// whose stages have no ttft/tpot (embed.go). meetsSLO uses it to pick the E2E SLO.
	ItemsPerS *float64 `json:"items_per_s,omitempty"`
}

type TSPoint struct {
	T        float64  `json:"t"`
	Inflight int64    `json:"inflight"`
	Running  *float64 `json:"running"`
	Waiting  *float64 `json:"waiting"`
	KV       *float64 `json:"kv"`
	TokS     *float64 `json:"tok_s,omitempty"` // tokens streamed to the client per second since the previous point
	// client health since the previous point
	CPU   *float64 `json:"cpu_pct,omitempty"` // ibench process CPU, % of the cores available to it
	RxBps *float64 `json:"rx_bps,omitempty"`  // wire bits per second received / sent
	TxBps *float64 `json:"tx_bps,omitempty"`
	LagMs *float64 `json:"lag_ms,omitempty"` // worst 100 ms timer lag in the interval
}

type GPUPoint struct {
	T      float64  `json:"t"`
	Util   *float64 `json:"util"`
	MemGB  *float64 `json:"mem_gb"`
	PowerW *float64 `json:"power_w"`
}

type Resolved struct {
	BaseURL     string  `json:"base_url"`
	MetricsURL  *string `json:"metrics_url"`
	Model       string  `json:"model"`
	MaxModelLen *int    `json:"max_model_len"`
	GPUs        *int    `json:"gpus,omitempty"`
	Seed        int64   `json:"seed"` // put it in config.seed to send the same prompts again
	// provenance and network (see nethealth.go, provenance.go)
	IbenchVersion string            `json:"ibench_version"`
	Client        *ClientInfo       `json:"client,omitempty"`
	Network       *NetworkProbe     `json:"network,omitempty"`
	ServerVersion string            `json:"server_version,omitempty"`
	CacheConfig   map[string]string `json:"cache_config,omitempty"`
}

type Calibration struct {
	TokensPerWord  float64 `json:"tokens_per_word"`
	OverheadTokens float64 `json:"overhead_tokens"`
}

type Progress struct {
	Phase string  `json:"phase"`
	Stage int     `json:"stage"`
	Total int     `json:"total"`
	Level float64 `json:"level"`
	Done  int     `json:"done"`
	Of    int     `json:"of"`
}

type Run struct {
	mu          sync.Mutex
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Status      string       `json:"status"`
	Created     string       `json:"created"`
	Owner       string       `json:"owner,omitempty"` // X-Forwarded-User from oauth-proxy; "" = anyone may stop/delete
	Group       *RunGroup    `json:"group,omitempty"` // set when the run is one target of a multi-target config
	Finished    *string      `json:"finished"`
	Error       *string      `json:"error"`
	Warnings    []string     `json:"warnings"`
	Config      Config       `json:"config"`
	Resolved    *Resolved    `json:"resolved"`
	Calibration *Calibration `json:"calibration"`
	Progress    Progress     `json:"progress"`
	Stages      []Stage      `json:"stages"`
	Timeseries  []TSPoint    `json:"timeseries"`
	GPUSeries   []GPUPoint   `json:"gpu_series"`

	// Search is the result of load.search (search.go); Stages are then in run order, not sorted by level.
	Search *SearchResult `json:"search,omitempty"`
}

// JSON snapshots the run under its lock (the runner mutates it concurrently).
func (r *Run) JSON() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, _ := json.Marshal(r)
	return b
}

func (r *Run) status() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Status
}

func (r *Run) update(f func()) {
	r.mu.Lock()
	f()
	r.mu.Unlock()
}

func nowISO() string    { return time.Now().UTC().Format("2006-01-02T15:04:05+00:00") }
func ptr[T any](v T) *T { return &v }
func round(v float64, d int) float64 {
	p := math.Pow(10, float64(d))
	return math.Round(v*p) / p
}

// ---------------------------------------------------------------- endpoint resolution

func saToken() string {
	b, err := os.ReadFile(saDir + "/token")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func caClient(caFile string, timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if pem, err := os.ReadFile(caFile); err == nil {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(pem)
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

func kubeGet(ctx context.Context, path string, out any) error {
	return kubeDo(ctx, "GET", path, "", nil, out)
}

// kubeDo calls the in-cluster API server with the ServiceAccount token (never another host).
func kubeDo(ctx context.Context, method, path, contentType string, body []byte, out any) error {
	tok := saToken()
	if tok == "" {
		return errors.New("küme dışında çalışıyor: pod/route adı çözülemez, URL girin")
	}
	req, _ := http.NewRequestWithContext(ctx, method, kubeAPI+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := caClient(saDir+"/ca.crt", 10*time.Second).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 200, 201:
		if out == nil {
			return nil
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
	case 403:
		return fmt.Errorf("yetki yok (%s): ServiceAccount RBAC ayarını kontrol edin", path)
	case 404:
		return fmt.Errorf("bulunamadı: %s", path)
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("kubernetes API HTTP %d (%s): %s", resp.StatusCode, path, strings.TrimSpace(string(msg)))
}

var trailingV1 = regexp.MustCompile(`/(v1/?)?$`)

// byName says whether the endpoint is found by name + namespace in the cluster.
func (ep Endpoint) byName() bool {
	return ep.Type == "service" || ep.Type == "route" || (ep.Type == "pod" && ep.URL == "")
}

// resolve turns an endpoint config into (root URL without /v1, metrics URL or "").
func resolve(ctx context.Context, ep Endpoint) (root, metrics string, err error) {
	byName := ep.byName()
	if byName && (!dnsName.MatchString(ep.Name) || !dnsName.MatchString(ep.Namespace)) {
		return "", "", fmt.Errorf("geçersiz ad/namespace: %q / %q", ep.Name, ep.Namespace)
	}
	switch {
	case ep.Type == "service":
		root = fmt.Sprintf("%s://%s.%s.svc.cluster.local:%d", ep.Scheme, ep.Name, ep.Namespace, ep.Port)
	case ep.Type == "route":
		var rt struct {
			Spec struct {
				Host string          `json:"host"`
				Path string          `json:"path"`
				TLS  json.RawMessage `json:"tls"`
			} `json:"spec"`
		}
		if err = kubeGet(ctx, fmt.Sprintf("/apis/route.openshift.io/v1/namespaces/%s/routes/%s", ep.Namespace, ep.Name), &rt); err != nil {
			return
		}
		scheme := "http"
		if len(rt.Spec.TLS) > 0 && string(rt.Spec.TLS) != "null" {
			scheme = "https"
		}
		root = scheme + "://" + rt.Spec.Host + rt.Spec.Path
	case byName: // pod
		var pod struct {
			Status struct {
				PodIP string `json:"podIP"`
				Phase string `json:"phase"`
			} `json:"status"`
		}
		if err = kubeGet(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", ep.Namespace, ep.Name), &pod); err != nil {
			return
		}
		if pod.Status.PodIP == "" {
			return "", "", fmt.Errorf("pod IP yok (durum: %s)", pod.Status.Phase)
		}
		root = fmt.Sprintf("%s://%s", ep.Scheme, net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(ep.Port)))
	default:
		u, perr := url.Parse(strings.TrimSpace(ep.URL))
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", "", errors.New("URL http:// veya https:// ile başlamalı")
		}
		root = strings.TrimSpace(ep.URL)
	}
	root = trailingV1.ReplaceAllString(strings.TrimRight(root, "/"), "")
	metrics = strings.TrimSpace(ep.MetricsURL)
	if metrics == "" && ep.Type != "litellm" {
		metrics = root + "/metrics"
	}
	return
}

func newClient(ep Endpoint, maxConns int, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy:               proxyDenyMetadata,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: denyMetadata}).DialContext,
		MaxIdleConns:        0,
		MaxIdleConnsPerHost: maxConns + 16,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: !ep.VerifyTLS},
		// HTTP/1.1 only: one stream per connection, like real independent clients.
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	// No redirects: Go drops Authorization on a cross-host redirect but forwards custom headers (X-Api-Key...).
	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var ec2Metadata6 = netip.MustParseAddr("fd00:ec2::254")

// denyMetadata refuses link-local targets (cloud metadata 169.254.169.254, fe80::/10) and AWS's IPv6
// metadata address. It runs at connect time, so a host name that resolves there is caught too.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

func metadataIP(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if nat64.Contains(ip) { // 64:ff9b::a9fe:a9fe is 169.254.169.254 through NAT64
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte(b[12:]))
	}
	return ip.IsLinkLocalUnicast() || ip == ec2Metadata6
}

func denyMetadata(_, address string, _ syscall.RawConn) error {
	host, _, _ := net.SplitHostPort(address)
	if ip, err := netip.ParseAddr(host); err == nil && metadataIP(ip) {
		return fmt.Errorf("%s: bağlantı-yerel/metadata adresine istek engellendi", host)
	}
	return nil
}

// proxyDenyMetadata: with HTTP(S)_PROXY the dial goes to the proxy, so denyMetadata never sees the target.
// Check the target host (and what it resolves to) before the request is handed to the proxy.
var envProxy = http.ProxyFromEnvironment // reads the env once per process; tests replace it

func proxyDenyMetadata(r *http.Request) (*url.URL, error) {
	p, err := envProxy(r)
	if p == nil || err != nil {
		return p, err
	}
	host := r.URL.Hostname()
	ips, _ := net.DefaultResolver.LookupNetIP(r.Context(), "ip", host)
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = append(ips, ip)
	}
	for _, ip := range ips {
		if metadataIP(ip) {
			return nil, fmt.Errorf("%s: bağlantı-yerel/metadata adresine istek engellendi", host)
		}
	}
	return p, nil
}

// reqAuth is what every request to the endpoint carries: the bearer key and the user's extra headers.
type reqAuth struct {
	key     string
	headers map[string]string
}

func authOf(ep Endpoint) reqAuth { return reqAuth{key: ep.APIKey, headers: ep.Headers} }

func withAuth(req *http.Request, a reqAuth) *http.Request {
	if a.key != "" {
		req.Header.Set("Authorization", "Bearer "+a.key)
	}
	for k, v := range a.headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	return req
}

// Headers that would break HTTP framing or that ibench must set itself.
var reservedHeaders = map[string]bool{"content-length": true, "transfer-encoding": true, "connection": true,
	"content-type": true, "upgrade": true, "te": true, "trailer": true, "keep-alive": true}

func validateHeaders(h map[string]string) error {
	if len(h) > 50 {
		return errors.New("endpoint.headers en fazla 50 header olabilir")
	}
	for k, v := range h {
		if k == "" || strings.IndexFunc(k, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
		}) >= 0 {
			return fmt.Errorf("endpoint.headers: geçersiz header adı %q", k)
		}
		if reservedHeaders[strings.ToLower(k)] {
			return fmt.Errorf("endpoint.headers: %s header'ı ayarlanamaz", k)
		}
		if len(v) > 8192 || strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("endpoint.headers: %s değeri geçersiz (satır sonu içeremez, en fazla 8192 karakter)", k)
		}
	}
	return nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandHeaderEnv replaces ${VAR} in header values with environment variables, so a secret need not be
// written into the config file. Only the CLI does this: the web server must not read its own environment
// into values that go to a user-chosen URL.
func expandHeaderEnv(h map[string]string) error {
	for k, v := range h {
		var missing string
		h[k] = envRef.ReplaceAllStringFunc(v, func(m string) string {
			name := envRef.FindStringSubmatch(m)[1]
			val, ok := os.LookupEnv(name)
			if !ok && missing == "" {
				missing = name
			}
			return val
		})
		if missing != "" {
			return fmt.Errorf("endpoint.headers: %s için %s ortam değişkeni tanımlı değil", k, missing)
		}
	}
	return validateHeaders(h)
}

// redactHeaders keeps the header names and hides the values, for the run file.
func redactHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k := range h {
		out[k] = "***"
	}
	return out
}

func listModels(ctx context.Context, c *http.Client, root string, auth reqAuth) ([]string, *int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", root+"/v1/models", nil)
	resp, err := c.Do(withAuth(req, auth))
	if err != nil {
		return nil, nil, fmt.Errorf("%s erişilemiyor: %w", root, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, nil, fmt.Errorf("/v1/models HTTP %d: %.200s", resp.StatusCode, body)
	}
	var m struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen *int   `json:"max_model_len"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, nil, fmt.Errorf("/v1/models yanıtı okunamadı: %w", err)
	}
	ids := []string{}
	for _, d := range m.Data {
		ids = append(ids, d.ID)
	}
	if len(m.Data) == 0 {
		return ids, nil, nil
	}
	return ids, m.Data[0].MaxModelLen, nil
}

type ProbeResult struct {
	BaseURL     string   `json:"base_url"`
	MetricsURL  *string  `json:"metrics_url"`
	MetricsOK   bool     `json:"metrics_ok"`
	Models      []string `json:"models"`
	MaxModelLen *int     `json:"max_model_len"`
}

func probe(ctx context.Context, ep Endpoint) (ProbeResult, error) {
	root, metrics, err := resolve(ctx, ep)
	if err != nil {
		return ProbeResult{}, err
	}
	c := newClient(ep, 4, 15*time.Second)
	models, maxLen, err := listModels(ctx, c, root, authOf(ep))
	if err != nil {
		return ProbeResult{}, err
	}
	res := ProbeResult{BaseURL: root, Models: models, MaxModelLen: maxLen}
	if metrics != "" {
		res.MetricsURL = &metrics
		m, _ := scrape(ctx, c, metrics, metricsAuth(root, metrics, authOf(ep)))
		_, res.MetricsOK = m["vllm:num_requests_running"]
	}
	return res, nil
}

// ---------------------------------------------------------------- vLLM /metrics

func parseMetrics(text string) map[string][]float64 {
	out := map[string][]float64{}
	for _, line := range strings.Split(text, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		i := strings.IndexAny(line, "{ ")
		if i <= 0 {
			continue
		}
		name, rest := line[:i], line[i:]
		if rest[0] == '{' {
			j := strings.LastIndexByte(rest, '}')
			if j < 0 {
				continue
			}
			rest = rest[j+1:]
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		if v, err := strconv.ParseFloat(f[0], 64); err == nil {
			out[name] = append(out[name], v)
		}
	}
	return out
}

func scrape(ctx context.Context, c *http.Client, u string, auth reqAuth) (map[string][]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(withAuth(req, auth))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return parseMetrics(string(b)), err
}

func sum(xs []float64) (s float64) {
	for _, x := range xs {
		s += x
	}
	return
}
func mean(xs []float64) float64 { return sum(xs) / float64(len(xs)) }

// mget returns the first present metric among names (vLLM renamed several across versions), aggregated over label sets.
func mget(m map[string][]float64, agg func([]float64) float64, names ...string) *float64 {
	for _, n := range names {
		if v, ok := m[n]; ok && len(v) > 0 {
			return ptr(agg(v))
		}
	}
	return nil
}

var (
	mRunning = []string{"vllm:num_requests_running"}
	mWaiting = []string{"vllm:num_requests_waiting"}
	mKV      = []string{"vllm:kv_cache_usage_perc", "vllm:gpu_cache_usage_perc"}
)

// counterDelta is b-a of a counter summed over label sets; nil when either scrape lacks it.
func counterDelta(a, b map[string][]float64, names ...string) *float64 {
	x, y := mget(a, sum, names...), mget(b, sum, names...)
	if x == nil || y == nil {
		return nil
	}
	return ptr(*y - *x)
}

func serverDelta(a, b map[string][]float64) *ServerStats {
	if a == nil || b == nil {
		return nil
	}
	delta := func(names ...string) float64 {
		if d := counterDelta(a, b, names...); d != nil {
			return *d
		}
		return 0
	}
	histMean := func(base string) *float64 {
		if dc := delta(base + "_count"); dc > 0 {
			return ptr(round(delta(base+"_sum")/dc*1000, 1))
		}
		return nil
	}
	s := &ServerStats{
		QueueMs:   histMean("vllm:request_queue_time_seconds"),
		PrefillMs: histMean("vllm:request_prefill_time_seconds"),
		DecodeMs:  histMean("vllm:request_decode_time_seconds"),
		TTFTms:    histMean("vllm:time_to_first_token_seconds"),
		E2Ems:     histMean("vllm:e2e_request_latency_seconds"),
	}
	if dq := delta("vllm:prefix_cache_queries_total", "vllm:prefix_cache_queries"); dq > 0 {
		s.PrefixHit = ptr(round(delta("vllm:prefix_cache_hits_total", "vllm:prefix_cache_hits")/dq*100, 1))
		s.prefixStage = true
	} else if v := mget(b, mean, "vllm:gpu_prefix_cache_hit_rate"); v != nil {
		s.PrefixHit = ptr(round(*v*100, 1))
	}
	s.Preemptions = counterDelta(a, b, "vllm:num_preemptions_total", "vllm:num_preemptions") // nil: server does not export it
	return s
}

// ---------------------------------------------------------------- statistics

func dist(xs []float64) *Dist {
	if len(xs) == 0 {
		return nil
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	q := func(p float64) float64 { // linear interpolation, same as numpy default
		k := p / 100 * float64(len(s)-1)
		f := math.Floor(k)
		c := math.Min(f+1, float64(len(s)-1))
		return s[int(f)] + (s[int(c)]-s[int(f)])*(k-f)
	}
	return &Dist{Mean: round(mean(s), 2), Min: round(s[0], 2), Max: round(s[len(s)-1], 2),
		P50: round(q(50), 2), P90: round(q(90), 2), P95: round(q(95), 2), P99: round(q(99), 2)}
}

type Result struct {
	OK                 bool
	Err                string
	Warm               bool      // first wave of a concurrency level: only its tokens count (throughput)
	Arrival            time.Time // scheduled send time (rate mode), else = Start; latencies count from here
	Start, First, Last time.Time
	FirstOut           time.Time // first non-reasoning token
	ITL                []float64 // ms between content chunks
	In                 int       // -1 when the server sent no usage
	Out                int
	SawReasoning       bool
	Model              string // model of the request (config.models mix)
	ToolCall           bool   // the answer streamed tool_calls deltas
	Turn               int    // turn of a multiturn session (1-based); 0 = not a session
	Text               string // received content, kept only for a session turn (the next turn's history)
}

func ms(d time.Duration) float64 { return float64(d) / 1e6 }

// tokensIn is the part of r's output streamed inside [lo, hi], spread evenly over [First, Last].
func tokensIn(r Result, lo, hi time.Time) float64 {
	if span := r.Last.Sub(r.First); span > 0 {
		if a, b := maxT(r.First, lo), minT(r.Last, hi); b.After(a) {
			return float64(r.Out) * float64(b.Sub(a)) / float64(span)
		}
		return 0
	}
	if !r.First.Before(lo) && !r.First.After(hi) {
		return float64(r.Out)
	}
	return 0
}

// share is the part (0..1) of r's lifetime [Start, Last] inside [lo, hi]. A warmup request that is still
// running when the measured window opens counts by this part in the per-second rates: the server works on
// it during the window, so leaving it out makes req/s too low (up to 20% at high concurrency).
func share(r Result, lo, hi time.Time) float64 {
	span := r.Last.Sub(r.Start)
	if span <= 0 {
		return 1
	}
	return max(0, float64(minT(r.Last, hi).Sub(maxT(r.Start, lo)))/float64(span))
}

func summarize(level float64, res []Result, slo SLO) Stage {
	s := Stage{Level: level, ErrorSamples: []ErrCount{}, Samples: [][]any{}}
	errs := map[string]int{}
	var ok []Result
	for _, r := range res {
		switch {
		case r.Warm:
			s.WarmupReqs++
		case r.OK:
			ok = append(ok, r)
		default:
			errs[r.Err]++
		}
	}
	for e, n := range errs {
		s.ErrorSamples = append(s.ErrorSamples, ErrCount{e, n})
	}
	sort.Slice(s.ErrorSamples, func(i, j int) bool { return s.ErrorSamples[i].Count > s.ErrorSamples[j].Count })
	if len(s.ErrorSamples) > 5 {
		s.ErrorSamples = s.ErrorSamples[:5]
	}
	s.Requests = len(res) - s.WarmupReqs
	s.OK, s.Errors = len(ok), s.Requests-len(ok)
	if len(ok) == 0 {
		return s
	}
	// measured window: first measured start → last measured end
	t0, t1, lastStart := ok[0].Start, ok[0].Last, ok[0].Start
	firstTok := ok[0].First
	for _, r := range res {
		if r.OK && r.First.Before(firstTok) {
			firstTok = r.First
		}
		if r.Warm {
			continue
		}
		if r.Start.Before(t0) {
			t0 = r.Start
		}
		if r.Start.After(lastStart) {
			lastStart = r.Start
		}
		end := r.Last
		if !r.OK {
			end = r.Start // failed requests: no token timeline
		}
		if end.After(t1) {
			t1 = end
		}
	}
	dur := t1.Sub(t0).Seconds()
	// Rates (req/s, input and output tok/s) count all work inside the window, also from warmup requests that
	// overlap it (they keep the server busy while the measured ones run), so in one table row
	// req/s × mean tokens ≈ tok/s (not equal: a request counts evenly over its duration, but its output tokens
	// only from the first one on, thus a long TTFT moves them apart). The steady window [first token, last measured start] leaves out the
	// start-up before any token arrives and the tail after the last send.
	steadyLo := maxT(t0, firstTok)
	var winReq, winOut, winIn, steadyTok float64
	for _, r := range res {
		if !r.OK {
			continue
		}
		winOut += tokensIn(r, t0, t1)
		steadyTok += tokensIn(r, steadyLo, lastStart)
		w := share(r, t0, t1)
		winReq += w
		if r.In >= 0 {
			winIn += w * float64(r.In)
		}
	}
	var outTok, inTok, nIn, good float64
	var ttft, ttfo, tpot, itl, e2e, dec, queue []float64
	var sendFT float64
	for _, r := range ok {
		outTok += float64(r.Out)
		if r.In >= 0 {
			inTok += float64(r.In)
			nIn++
		}
		// TTFT/E2E start at the scheduled arrival: in rate mode they include the wait for a
		// max_concurrency slot (client_queue), as a real user would see it. Elsewhere Arrival = Start.
		ft, e := ms(r.First.Sub(r.Arrival)), ms(r.Last.Sub(r.Arrival))
		ttft, e2e, dec = append(ttft, ft), append(e2e, e), append(dec, e-ft)
		sendFT += ms(r.First.Sub(r.Start))
		itl = append(itl, r.ITL...)
		var tp any
		if r.Out > 1 {
			v := ms(r.Last.Sub(r.First)) / float64(r.Out-1)
			tpot = append(tpot, v)
			tp = round(v, 2)
		}
		if r.SawReasoning && !r.FirstOut.IsZero() {
			ttfo = append(ttfo, ms(r.FirstOut.Sub(r.Arrival)))
		}
		if q := ms(r.Start.Sub(r.Arrival)); q > 0 {
			queue = append(queue, q)
		}
		if ft <= slo.TTFTms && (r.Out <= 1 || ms(r.Last.Sub(r.First))/float64(r.Out-1) <= slo.TPOTms) {
			good++
		}
		if len(s.Samples) < 2000 { // ponytail: samples capped to keep run JSON small
			var in any
			if r.In >= 0 {
				in = r.In
			}
			s.Samples = append(s.Samples, []any{round(ft, 1), tp, round(e, 1), in, r.Out})
		}
	}
	n := float64(len(ok))
	s.sendTTFT = sendFT / n
	s.winS, s.winStart, s.winEnd = dur, t0, t1
	s.DurationS = round(dur, 2)
	s.ReqPerS = round(winReq/dur, 3)
	s.OutTokPerS = round(winOut/dur, 1)
	s.InTokPerS = round(winIn/dur, 1)
	s.TotalTokPerS = round((winIn+winOut)/dur, 1)
	if nIn > 0 {
		s.InTokensMean = round(inTok/nIn, 1) // only requests whose usage reported the prompt
	}
	s.OutTokensMean = round(outTok/n, 1)
	if w := lastStart.Sub(steadyLo).Seconds(); w > 0 && w >= 0.25*dur {
		s.SteadyOutTokS = ptr(round(steadyTok/w, 1))
	}
	s.TTFT, s.TTFO, s.TPOT, s.ITL, s.E2E, s.Decode = dist(ttft), dist(ttfo), dist(tpot), dist(itl), dist(e2e), dist(dec)
	s.ClientQueue = dist(queue)
	if s.TPOT != nil && s.TPOT.P50 > 0 {
		s.UserTokPerS = ptr(round(1000/s.TPOT.P50, 1))
	}
	s.GoodputPct = round(good/float64(s.Requests)*100, 1)
	s.GoodputRPS = round(good/n*winReq/dur, 3)
	return s
}

func maxT(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
func minT(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// meetsSLO: p95 TTFT and p95 TPOT within the SLO and at most 1% errors. recommend and load.search use it.
func meetsSLO(s *Stage, slo SLO) bool {
	if s.ItemsPerS != nil { // embeddings / rerank: p95 E2E ≤ slo.e2e_ms
		return meetsSLOItems(s, slo)
	}
	return s.TTFT != nil && float64(s.Errors) <= 0.01*float64(s.Requests) &&
		s.TTFT.P95 <= slo.TTFTms && (s.TPOT == nil || s.TPOT.P95 <= slo.TPOTms)
}

// recommend returns the highest load level whose every stage meets the SLO (a level measured twice, as by
// load.search confirm, must pass both times). Stages may be in any order; of one level the last stage wins.
func recommend(r *Run) *Stage {
	fail := map[float64]bool{}
	for i := range r.Stages {
		if !meetsSLO(&r.Stages[i], r.Config.SLO) {
			fail[r.Stages[i].Level] = true
		}
	}
	var best *Stage
	for i := range r.Stages {
		if s := &r.Stages[i]; !fail[s.Level] && (best == nil || s.Level >= best.Level) {
			best = s
		}
	}
	return best
}

// ---------------------------------------------------------------- prompts

type Message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type Req struct {
	Messages  []Message
	MaxTokens int
	Turn      int   // multiturn: turn number (1-based); 0 = a single request
	Later     []Req // multiturn, turn 1 only: the new user message and max_tokens of each later turn
}

type shareRow struct {
	Prompt      string `json:"prompt"`
	OutputWords int    `json:"output_words"`
}

var fallbackWords = strings.Fields(`system model request latency token server cluster memory network data value result process
function stream batch queue cache layer weight matrix vector input output signal answer question history river mountain
city market garden window letter number simple complex quick slow bright dark happy careful modern ancient public private`)

func sharegptRows() []shareRow {
	var rows []shareRow
	for _, line := range bytes.Split(sharegptData, []byte("\n")) {
		var r shareRow
		if json.Unmarshal(line, &r) == nil && r.Prompt != "" {
			rows = append(rows, r)
		}
	}
	return rows
}

func vocabulary() []string {
	seen := map[string]bool{}
	rows := sharegptRows()
	for i := 0; i < len(rows) && i < 400; i++ {
		for _, w := range strings.Fields(rows[i].Prompt) {
			w = strings.ToLower(w)
			if len(w) < 14 && strings.IndexFunc(w, func(r rune) bool { return r < 'a' || r > 'z' }) < 0 {
				seen[w] = true
			}
		}
	}
	if len(seen) < 500 {
		return fallbackWords
	}
	out := make([]string, 0, len(seen))
	for w := range seen {
		out = append(out, w)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------- runner

type Runner struct {
	run     *Run
	cfg     Config
	auth    reqAuth
	dataDir string
	save    func(*Run)

	client           *http.Client
	root, metricsURL string
	model            string
	ignoreEOS        bool
	rnd              *rand.Rand // prompt content; each load level reseeds it (stageRand)
	nrnd             *rand.Rand // nonces and calibration words: per target, see execute
	seed             int64      // the content seed (resolved.seed)
	levelN           map[float64]int
	idx              int           // target index in a group (0 for a single run)
	share            *promptShare  // same_prompts of a group (multi.go); nil = own seed and calibration
	pcal             *Calibration  // the calibration that sets word counts (the group's when shared)
	deck             []int         // dataset rows not yet used in the current shuffle
	estE2E           time.Duration // expected request duration, spreads the worker starts of a level
	vocab            []string
	inflight         atomic.Int64
	streamed         atomic.Int64 // content chunks received so far (≈ output tokens), for the live tok/s series
	metricsMu        sync.Mutex
	metrics          map[string][]float64
	prom             *http.Client
	promURL          string
	promToken        string
	smi              *smiSampler
	wire             *wireCounter // bytes on the load client's sockets
	lag              *lagMeter
	t0               time.Time
	cancel           context.CancelFunc
	wl               *workloadState // config.models picker; nil = every request goes to model
}

func NewRunner(id string, cfg Config, dataDir string, save func(*Run)) *Runner {
	auth := authOf(cfg.Endpoint)
	cfg.Endpoint.APIKey = "" // never persisted
	cfg.Endpoint.Headers = redactHeaders(cfg.Endpoint.Headers)
	name := cfg.Name
	if name == "" {
		name = id
	}
	run := &Run{ID: id, Name: name, Status: "running", Created: nowISO(), Warnings: []string{}, Config: cfg,
		Progress: Progress{Phase: "başlıyor"}, Stages: []Stage{}, Timeseries: []TSPoint{}, GPUSeries: []GPUPoint{}}
	return &Runner{run: run, cfg: cfg, auth: auth, dataDir: dataDir, save: save}
}

func (rn *Runner) warn(msg string) {
	rn.run.update(func() { rn.run.Warnings = append(rn.run.Warnings, msg) })
}
func (rn *Runner) Stop() { rn.cancel() }

func (rn *Runner) Run(ctx context.Context) {
	ctx, rn.cancel = context.WithCancel(ctx)
	defer rn.cancel()
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		return rn.execute(ctx)
	}()
	rn.run.update(func() {
		switch {
		case err == nil:
			rn.run.Status = "done"
		case errors.Is(err, errSkipped):
			rn.run.Status = "skipped" // the reason is in the warnings
		case ctx.Err() != nil:
			rn.run.Status = "stopped"
		default:
			rn.run.Status = "failed"
			rn.run.Error = ptr(err.Error())
		}
		rn.run.Finished = ptr(nowISO())
	})
	rn.save(rn.run)
}

func (rn *Runner) send(ctx context.Context, rq Req, ignoreEOS bool, arrival time.Time) (r Result) {
	if rn.cfg.itemsAPI() {
		return rn.sendItems(ctx, rq, arrival)
	}
	body := map[string]any{"model": rn.model, "messages": rq.Messages, "max_tokens": rq.MaxTokens,
		"stream": true, "stream_options": map[string]any{"include_usage": true}}
	if ignoreEOS {
		body["ignore_eos"], body["min_tokens"] = true, rq.MaxTokens
	}
	r.Model = rn.shapeBody(body) // extra_body, tools, model mix (workload.go)
	b, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(rn.cfg.Load.TimeoutS*float64(time.Second)))
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", rn.root+"/v1/chat/completions", bytes.NewReader(b))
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
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var ch struct {
		Choices []struct {
			Delta struct {
				Content          string          `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				Reasoning        string          `json:"reasoning"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	chunks, finished, usage := 0, false, false
	var end time.Time // arrival of the finish_reason chunk
	r.Turn = rq.Turn
	var text strings.Builder
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[5:])
		if bytes.Equal(payload, []byte("[DONE]")) {
			finished = true
			break
		}
		now := time.Now()
		ch.Choices, ch.Usage, ch.Error = nil, nil, nil
		if err := json.Unmarshal(payload, &ch); err != nil {
			r.Err = "stream JSON: " + err.Error()
			return
		}
		if len(ch.Error) > 0 && string(ch.Error) != "null" {
			r.Err = fmt.Sprintf("stream: %.160s", ch.Error)
			return
		}
		if ch.Usage != nil {
			r.In, r.Out, usage = ch.Usage.PromptTokens, ch.Usage.CompletionTokens, true
		}
		for _, c := range ch.Choices {
			if c.FinishReason != nil && *c.FinishReason != "" {
				finished, end = true, now
			}
			d := c.Delta
			tool := len(d.ToolCalls) > 0 && string(d.ToolCalls) != "null" // tool_call deltas are answer tokens (TTFT)
			answer := d.Content != "" || tool
			r.ToolCall = r.ToolCall || tool
			thinking := d.ReasoningContent != "" || d.Reasoning != ""
			if !answer && !thinking {
				continue // role-only / empty chunks don't count as tokens
			}
			if r.First.IsZero() {
				r.First = now
			} else {
				r.ITL = append(r.ITL, ms(now.Sub(r.Last)))
			}
			if answer && r.FirstOut.IsZero() {
				r.FirstOut = now
			}
			r.SawReasoning = r.SawReasoning || thinking
			if rq.Turn > 0 && text.Len() < 8*rq.MaxTokens+4096 { // the history sent back next turn stays bounded
				text.WriteString(d.Content)
			}
			r.Last = now
			chunks++
			if chunks > 4*rq.MaxTokens+64 { // a server that ignores max_tokens would grow ITL and memory without end
				r.Err = fmt.Sprintf("sunucu max_tokens (%d) değerinden çok daha fazla parça gönderdi", rq.MaxTokens)
				return
			}
			rn.streamed.Add(1)
		}
	}
	if err := sc.Err(); err != nil {
		r.Err = shortErr(err)
		return
	}
	// a stream that closes without [DONE] or a finish_reason was cut (proxy timeout, pod restart)
	if !finished {
		r.Err = "akış yarıda kesildi ([DONE] / finish_reason gelmedi)"
		return
	}
	if r.First.IsZero() {
		r.Err = "boş yanıt (token gelmedi)"
		return
	}
	if r.Out == 0 {
		r.Out = chunks
	}
	// The last token of a natural stop (EOS) has no text: it comes as an empty chunk with a finish_reason, but
	// usage counts it. Without its time TPOT and E2E are too low (a 2-token answer would have TPOT 0).
	if usage && end.After(r.Last) {
		r.Last = end
	}
	r.Text = text.String()
	// With ignore_eos the server must produce exactly max_tokens; fewer means it stopped early
	// (ignore_eos not applied, or aborted), so the request is not a valid sample of the load.
	if ignoreEOS && usage && r.Out < rq.MaxTokens {
		r.Err = fmt.Sprintf("ignore_eos uygulanmadı: %d yerine %d token üretildi", rq.MaxTokens, r.Out)
		return
	}
	r.OK = true
	return
}

func shortErr(err error) string {
	s := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		s = "zaman aşımı (timeout_s)"
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func (rn *Runner) wordsFor(tokens int) int {
	c := rn.pcal
	return max(1, int(math.Round((float64(tokens)-c.OverheadTokens)/c.TokensPerWord)))
}

func (rn *Runner) words(n int) string { return rn.wordsWith(rn.rnd, n) }

// nonce is the random lead of a user message, from the target's own source.
func (rn *Runner) nonce() string { return rn.wordsWith(rn.nrnd, nonceWords) }

func (rn *Runner) wordsWith(r *rand.Rand, n int) string {
	w := make([]string, n)
	for i := range w {
		w[i] = rn.vocab[r.Intn(len(rn.vocab))]
	}
	return strings.Join(w, " ")
}

// subSeed derives an independent seed from seed and key.
func subSeed(seed int64, key string) int64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%d/%s", seed, key)
	return int64(h.Sum64())
}

// stageRand gives each load level its own content source, derived from the seed and the level (and how often
// that level was measured: load.search confirm). So the prompts of a level do not depend on earlier levels or
// on how many extra requests min_duration_s added, and every target of a group gets the same prompts at the
// same level. Dataset rows are shuffled per level.
func (rn *Runner) stageRand(level float64) {
	if rn.levelN == nil {
		rn.levelN = map[float64]int{}
	}
	rn.levelN[level]++
	rn.rnd, rn.deck = rand.New(rand.NewSource(subSeed(rn.seed, fmt.Sprintf("level/%g/%d", level, rn.levelN[level])))), nil
}

const nonceWords = 4

// withNonce copies msgs and starts the first user message with random words, so no two requests (in this
// run, another level, an earlier run or another target of the group) share a first KV block and vLLM's
// prefix cache cannot skip their prefill. Messages before it (the shared_prefix_tokens system prompt) stay
// shared on purpose. The nonce comes from rn.nrnd, so the text after it is the same for every target.
func (rn *Runner) withNonce(msgs []Message) []Message {
	out := append([]Message(nil), msgs...)
	for i, m := range out {
		if c, ok := m.Content.(string); ok && m.Role == "user" {
			out[i].Content = rn.nonce() + "\n" + c
			break
		}
	}
	return rn.addImages(out) // dataset.images (workload.go)
}

// draw returns the next index of a shuffled deck of n items: no repeats until all n are used, then a new shuffle.
func (rn *Runner) draw(n int) int {
	if len(rn.deck) == 0 {
		rn.deck = rn.rnd.Perm(n)
	}
	i := rn.deck[0]
	rn.deck = rn.deck[1:]
	return i
}

func (rn *Runner) buildPool(n int) ([]Req, error) {
	if rn.cfg.itemsAPI() {
		return rn.buildItemsPool(n)
	}
	ds := rn.cfg.Dataset
	pool := make([]Req, 0, n)
	switch ds.Type {
	case "synthetic":
		var prefix []Message
		if ds.SharedPrefixTokens > 0 {
			prefix = []Message{{"system", rn.words(rn.wordsFor(ds.SharedPrefixTokens))}}
		}
		for i := 0; i < n; i++ {
			isl := max(1, int(math.Round(rn.rnd.NormFloat64()*ds.InputStd+float64(ds.InputTokens))))
			osl := max(1, int(math.Round(rn.rnd.NormFloat64()*ds.OutputStd+float64(ds.OutputTokens))))
			// the nonce words are part of the input length budget
			msgs := append(append([]Message{}, prefix...), Message{"user", rn.words(max(1, rn.wordsFor(isl)-nonceWords))})
			pool = append(pool, Req{Messages: rn.withNonce(msgs), MaxTokens: osl})
		}
		return pool, nil
	case "multiturn":
		return rn.sessionPool(n), nil
	case "sharegpt":
		rows := sharegptRows()
		if len(rows) == 0 {
			return nil, errors.New("ShareGPT veri seti bu binary'de yok; sentetik ya da özel veri seti kullanın")
		}
		tpw := rn.pcal.TokensPerWord
		for i := 0; i < n; i++ {
			r := rows[rn.draw(len(rows))]
			mt := min(ds.OutputTokens, max(4, int(math.Round(float64(r.OutputWords)*tpw))))
			pool = append(pool, Req{Messages: rn.withNonce([]Message{{"user", r.Prompt}}), MaxTokens: mt})
		}
		return pool, nil
	}
	path := filepath.Join(rn.dataDir, "datasets", ds.CustomName)
	if ds.CustomName == "" || filepath.Base(ds.CustomName) != ds.CustomName {
		return nil, fmt.Errorf("veri seti bulunamadı: %q", ds.CustomName)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("veri seti okunamadı: %w", err)
	}
	var items []Req
	for _, line := range bytes.Split(b, []byte("\n")) {
		var row struct {
			Prompt    string    `json:"prompt"`
			Messages  []Message `json:"messages"`
			MaxTokens int       `json:"max_tokens"`
		}
		if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &row) != nil {
			continue
		}
		msgs := row.Messages
		if len(msgs) == 0 {
			msgs = []Message{{"user", row.Prompt}}
		}
		mt := row.MaxTokens
		if mt <= 0 {
			mt = ds.OutputTokens
		}
		items = append(items, Req{Messages: msgs, MaxTokens: mt})
	}
	if len(items) == 0 {
		return nil, errors.New("veri setinde geçerli satır yok")
	}
	for i := 0; i < n; i++ {
		it := items[rn.draw(len(items))]
		pool = append(pool, Req{Messages: rn.withNonce(it.Messages), MaxTokens: it.MaxTokens})
	}
	return pool, nil
}

func (rn *Runner) scrapeNow(ctx context.Context) map[string][]float64 {
	if rn.metricsURL == "" {
		return nil
	}
	m, err := scrape(ctx, rn.client, rn.metricsURL, metricsAuth(rn.root, rn.metricsURL, rn.auth))
	rn.metricsMu.Lock()
	defer rn.metricsMu.Unlock()
	if err == nil {
		rn.metrics = m
	}
	return rn.metrics
}

func (rn *Runner) telemetryLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last, lastN := time.Now(), rn.streamed.Load()
	cs := newClientSampler(rn.wire)
	for {
		m := rn.scrapeNow(ctx)
		p := TSPoint{T: round(time.Since(rn.t0).Seconds(), 1), Inflight: rn.inflight.Load(),
			Running: mget(m, sum, mRunning...), Waiting: mget(m, sum, mWaiting...)}
		if now, n := time.Now(), rn.streamed.Load(); now.Sub(last) > 100*time.Millisecond {
			p.TokS = ptr(round(float64(n-lastN)/now.Sub(last).Seconds(), 1))
			last, lastN = now, n
		}
		if kv := mget(m, mean, mKV...); kv != nil {
			p.KV = ptr(round(*kv*100, 1))
		}
		cpu, rx, tx := cs.sample()
		p.CPU, p.RxBps, p.TxBps = ptr(round(cpu, 1)), ptr(round(rx, 0)), ptr(round(tx, 0))
		p.LagMs = ptr(round(rn.lag.takeMax(), 1))
		rn.run.update(func() { rn.run.Timeseries = append(rn.run.Timeseries, p) })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (rn *Runner) promQuery(ctx context.Context, path string, params url.Values) ([]struct {
	Value  []any   `json:"value"`
	Values [][]any `json:"values"`
}, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", rn.promURL+path+"?"+params.Encode(), nil)
	withAuth(req, reqAuth{key: rn.promToken})
	resp, err := rn.prom.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("prometheus HTTP %d: %s", resp.StatusCode, b)
	}
	var out struct {
		Data struct {
			Result []struct {
				Value  []any   `json:"value"`
				Values [][]any `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out.Data.Result, err
}

// setupGPU prefers Prometheus/DCGM and falls back to local nvidia-smi sampling.
func (rn *Runner) setupGPU(ctx context.Context) {
	reason := rn.setupPrometheus(ctx)
	if rn.prom != nil {
		return
	}
	if rn.cfg.LocalGPU {
		g, err := newSMISampler(ctx)
		if err == nil {
			rn.smi = g
			rn.run.update(func() { rn.run.Resolved.GPUs = ptr(g.gpus) })
			go g.loop(ctx)
			return
		}
		if reason == "" {
			reason = "Yerel GPU telemetrisi kapalı: " + err.Error()
		} else {
			reason += "; yerel GPU telemetrisi de kapalı: " + err.Error()
		}
	}
	if reason != "" {
		rn.warn(reason)
	}
}

// setupPrometheus returns why Prometheus telemetry is unavailable ("" when active or disabled).
func (rn *Runner) setupPrometheus(ctx context.Context) string {
	p := rn.cfg.Prometheus
	if !p.Enabled {
		return ""
	}
	p.URL = strings.TrimSpace(p.URL)
	if p.URL == "" && saToken() == "" {
		return "GPU telemetrisi atlandı: küme içinde değil ve Prometheus URL'i verilmedi"
	}
	rn.promURL = strings.TrimRight(p.URL, "/")
	if rn.promURL == "" || rn.promURL == thanos {
		// The ServiceAccount token goes only to the built-in in-cluster Thanos, never to a URL the user chose.
		rn.promURL, rn.promToken = thanos, saToken()
		rn.prom = caClient(saDir+"/service-ca.crt", 15*time.Second)
	} else {
		rn.promToken = p.Token
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second, Control: denyMetadata}).DialContext
		tr.Proxy = proxyDenyMetadata
		rn.prom = &http.Client{Transport: tr, Timeout: 15 * time.Second}
	}
	res, err := rn.promQuery(ctx, "/api/v1/query", url.Values{"query": {fmt.Sprintf("count(DCGM_FI_DEV_GPU_UTIL{%s})", p.GPUSelector)}})
	if err == nil && len(res) == 0 {
		err = errors.New("seçiciye uyan DCGM_FI_DEV_GPU_UTIL serisi yok")
	}
	if err != nil {
		rn.prom = nil
		return "GPU telemetrisi kapalı: " + err.Error()
	}
	if len(res[0].Value) == 2 {
		if s, ok := res[0].Value[1].(string); ok {
			n, _ := strconv.ParseFloat(s, 64)
			if p.GPUSelector == "" && n > 8 { // most likely every GPU of the cluster, not the model's
				rn.warn(fmt.Sprintf("gpu_selector boş: GPU metrikleri kümedeki %d GPU'nun hepsinden geliyor, yalnız bu modelinkilerden değil; "+
					"GPU başına tok/s hesaplanmadı. prometheus.gpu_selector girin (ör. exported_namespace=\"model-ns\")", int(n)))
			} else {
				rn.run.update(func() { rn.run.Resolved.GPUs = ptr(int(n)) })
			}
		}
	}
	return ""
}

func (rn *Runner) gpuStage(ctx context.Context, start, end time.Time) *GPUStats {
	sel := rn.cfg.Prometheus.GPUSelector
	queries := []string{
		fmt.Sprintf("avg(DCGM_FI_DEV_GPU_UTIL{%s})", sel),
		fmt.Sprintf("sum(DCGM_FI_DEV_FB_USED{%s})/1024", sel),
		fmt.Sprintf("sum(DCGM_FI_DEV_POWER_USAGE{%s})", sel),
	}
	series := make([]map[float64]float64, 3)
	for i, q := range queries {
		res, err := rn.promQuery(ctx, "/api/v1/query_range", url.Values{"query": {q}, "step": {"5"},
			"start": {strconv.FormatInt(start.Unix(), 10)}, "end": {strconv.FormatInt(end.Unix()+1, 10)}})
		if err != nil {
			rn.warn("GPU metrikleri okunamadı: " + err.Error())
			rn.prom = nil
			return nil
		}
		series[i] = map[float64]float64{}
		if len(res) > 0 {
			for _, v := range res[0].Values {
				t, _ := v[0].(float64)
				s, _ := v[1].(string)
				f, err := strconv.ParseFloat(s, 64)
				if err == nil {
					series[i][t] = f
				}
			}
		}
	}
	if len(series[0]) == 0 {
		return nil
	}
	vals := func(m map[float64]float64) (xs []float64) {
		for _, v := range m {
			xs = append(xs, v)
		}
		return
	}
	ts := make([]float64, 0, len(series[0]))
	for t := range series[0] {
		ts = append(ts, t)
	}
	sort.Float64s(ts)
	pts := make([]GPUPoint, 0, len(ts))
	get := func(m map[float64]float64, t float64) *float64 {
		if v, ok := m[t]; ok {
			return ptr(round(v, 1))
		}
		return nil
	}
	for _, t := range ts {
		pts = append(pts, GPUPoint{T: round(t-float64(rn.t0.UnixNano())/1e9, 1), Util: get(series[0], t), MemGB: get(series[1], t), PowerW: get(series[2], t)})
	}
	rn.run.update(func() { rn.run.GPUSeries = append(rn.run.GPUSeries, pts...) })
	u := vals(series[0])
	g := &GPUStats{UtilMean: round(mean(u), 1), UtilMax: round(maxOf(u), 1)}
	if m := vals(series[1]); len(m) > 0 {
		g.MemMaxGB = ptr(round(maxOf(m), 1))
	}
	if p := vals(series[2]); len(p) > 0 {
		g.PowerMean = ptr(round(mean(p), 1))
	}
	return g
}

func maxOf(xs []float64) float64 {
	m := math.Inf(-1)
	for _, x := range xs {
		m = math.Max(m, x)
	}
	return m
}

// calibrate measures tokens/word with two tiny requests (no tokenizer download) and checks ignore_eos support.
func (rn *Runner) calibrate(ctx context.Context) error {
	if rn.cfg.itemsAPI() {
		return rn.calibrateItems(ctx)
	}
	mk := func(words, maxTok int) Req {
		return Req{Messages: []Message{{"user", rn.wordsWith(rn.nrnd, words)}}, MaxTokens: maxTok}
	}
	r1 := rn.send(ctx, mk(100, 16), rn.ignoreEOS, time.Time{})
	if !r1.OK && rn.ignoreEOS {
		why := r1.Err
		if r1 = rn.send(ctx, mk(100, 16), false, time.Time{}); r1.OK {
			rn.ignoreEOS = false
			rn.warn("Endpoint ignore_eos/min_tokens parametrelerini reddetti ya da uygulamadı (" + why + "); çıkış uzunlukları modele bağlı olacak")
		}
	}
	if !r1.OK {
		return fmt.Errorf("ilk istek başarısız: %s", r1.Err)
	}
	if r1.Out > 1 { // single-user estimate of one full request, until a level has measured it under load
		tpot := r1.Last.Sub(r1.First) / time.Duration(r1.Out-1)
		rn.estE2E = r1.First.Sub(r1.Start) + tpot*time.Duration(rn.cfg.Dataset.OutputTokens-1)
	}
	r2 := rn.send(ctx, mk(600, 1), false, time.Time{})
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

// prewarm opens n keep-alive connections with cheap GETs so TCP/TLS setup doesn't land in TTFT.
func (rn *Runner) prewarm(ctx context.Context, n int) {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, "GET", rn.root+"/v1/models", nil)
			if resp, err := rn.client.Do(withAuth(req, rn.auth)); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
}

func gammaSample(r *rand.Rand, k, theta float64) float64 { // Marsaglia–Tsang
	if k < 1 {
		return gammaSample(r, k+1, theta) * math.Pow(r.Float64(), 1/k)
	}
	d := k - 1.0/3
	c := 1 / math.Sqrt(9*d)
	for {
		x := r.NormFloat64()
		v := 1 + c*x
		if v <= 0 {
			continue
		}
		v = v * v * v
		u := r.Float64()
		if u < 1-0.0331*x*x*x*x || math.Log(u) < 0.5*x*x+d*(1-v+math.Log(v)) {
			return d * v * theta
		}
	}
}

func (rn *Runner) runStage(ctx context.Context, level float64, reqs []Req) []Result {
	// have says whether reqs[i] exists; past the end it adds requests while the stage is shorter than
	// min_duration_s (now = the time the request would be sent). Only this goroutine touches reqs and rn.rnd.
	deadline := time.Now().Add(time.Duration(rn.cfg.Load.MinDurationS * float64(time.Second)))
	var spare []Req
	have := func(i int, now time.Time) bool {
		if i < len(reqs) {
			return true
		}
		if ctx.Err() != nil || !now.Before(deadline) {
			return false
		}
		if len(spare) == 0 {
			if spare, _ = rn.buildPool(64); len(spare) == 0 { // a batch: custom datasets read their file per call
				return false
			}
		}
		reqs, spare = append(reqs, spare[0]), spare[1:]
		rn.run.update(func() { rn.run.Progress.Of += reqCount(reqs[len(reqs)-1:]) })
		return true
	}
	var mu sync.Mutex
	results := make([]Result, 0, len(reqs))
	done := func(r Result) {
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
		rn.run.update(func() { rn.run.Progress.Done++ })
	}
	var wg sync.WaitGroup
	if rn.cfg.Load.Mode == "concurrency" {
		// Workers start spread evenly over one expected request duration, not all at once: a common start
		// makes lockstep waves (all prefills together and, with ignore_eos, all finishing together) that
		// last the whole level. Each worker's first request is the level's warmup (Warm): it carries the
		// start-up ramp, so only its tokens inside the measured window count (throughput), not its latency.
		jobs := make(chan Req)
		nw := int(level)
		for i := 0; i < nw; i++ {
			wg.Add(1)
			go func(delay time.Duration) {
				defer wg.Done()
				select {
				case <-time.After(delay):
				case <-ctx.Done():
				}
				warm := true
				for rq := range jobs {
					rn.sendJob(ctx, rq, time.Time{}, warm, func(rq Req, _ time.Time) (Result, bool) {
						return rn.send(ctx, rq, rn.ignoreEOS, time.Time{}), true
					}, done)
					warm = false
				}
			}(rn.estE2E * time.Duration(i) / time.Duration(nw))
		}
	feed:
		for i := 0; have(i, time.Now()); i++ {
			select {
			case jobs <- reqs[i]:
			case <-ctx.Done():
				break feed
			}
		}
		close(jobs)
	} else {
		// absolute schedule (no drift); requests waiting on the cap record client queue time
		sem := make(chan struct{}, rn.cfg.Load.MaxConcurrency)
		b := rn.cfg.Load.Burstiness
		next := time.Now()
		for i := 0; have(i, next); i++ {
			rq := reqs[i]
			select {
			case <-time.After(time.Until(next)):
			case <-ctx.Done():
			}
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			go func(rq Req, arrival time.Time) {
				defer wg.Done()
				rn.sendJob(ctx, rq, arrival, false, func(rq Req, arrival time.Time) (Result, bool) {
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						return Result{}, false
					}
					defer func() { <-sem }()
					return rn.send(ctx, rq, rn.ignoreEOS, arrival), true
				}, done)
			}(rq, next)
			next = next.Add(time.Duration(gammaSample(rn.rnd, b, 1/(level*b)) * float64(time.Second)))
		}
	}
	wg.Wait()
	return results
}

func (rn *Runner) execute(ctx context.Context) error {
	cfg, load := rn.cfg, rn.cfg.Load
	seed := cfg.Seed
	if sh := rn.share; sh != nil {
		seed = sh.seed
		if rn.idx == sh.owner { // a failure before calibration must not leave the other targets waiting
			defer sh.publish(&Calibration{TokensPerWord: 1.3})
		}
	}
	if seed == 0 {
		seed = time.Now().UnixNano()
	}
	// Content (rnd) comes from the seed alone; nonces (nrnd) also from the target index, so two targets on
	// one server never share a prompt prefix while the text after the nonce is the same.
	rn.seed, rn.rnd = seed, rand.New(rand.NewSource(seed))
	rn.nrnd = rand.New(rand.NewSource(subSeed(seed, fmt.Sprintf("nonce/%d", rn.idx))))
	rn.vocab = vocabulary()
	rn.ignoreEOS = cfg.IgnoreEOS
	var err error
	if rn.root, rn.metricsURL, err = resolve(ctx, cfg.Endpoint); err != nil {
		return err
	}
	top, total := load.MaxConcurrency, len(load.Levels)
	if load.Mode == "concurrency" {
		top = int(maxOf(load.Levels))
	}
	if sc := load.Search; sc != nil {
		total = sc.MaxSteps
		if sc.Confirm {
			total++
		}
		if load.Mode == "concurrency" {
			top = int(math.Round(sc.Max))
		}
	}
	rn.client = newClient(cfg.Endpoint, max(top, load.Warmup), 0)
	rn.wire, rn.lag = &wireCounter{}, &lagMeter{}
	tr := rn.client.Transport.(*http.Transport)
	tr.DialContext = rn.wire.wrap(tr.DialContext)
	models, maxLen, err := listModels(ctx, rn.client, rn.root, rn.auth)
	if err != nil {
		return err
	}
	rn.model = cfg.Model
	rn.initWorkload(models, seed) // config.models (workload.go)
	if rn.model == "" && len(models) > 0 {
		rn.model = models[0]
	}
	if rn.model == "" {
		return errors.New("model adı yok ve /v1/models boş döndü")
	}
	res := &Resolved{BaseURL: rn.root, Model: rn.model, MaxModelLen: maxLen, Seed: seed,
		IbenchVersion: version, Client: clientInfo(), Network: probeNetwork(ctx, rn.client, cfg.Endpoint, rn.root, rn.auth)}
	if rn.metricsURL != "" {
		if _, ok := rn.scrapeNow(ctx)["vllm:num_requests_running"]; ok {
			res.MetricsURL = ptr(rn.metricsURL)
		} else {
			w := fmt.Sprintf("vLLM /metrics okunamadı (%s); sunucu tarafı prefill/decode/KV cache verisi olmayacak", rn.metricsURL)
			if origin(rn.root) != origin(rn.metricsURL) && (rn.auth.key != "" || len(rn.auth.headers) > 0) {
				w += ". metrics_url endpoint'ten farklı bir sunucu olduğu için api_key ve headers oraya gönderilmedi; bu adres kimlik istiyorsa kimliksiz okunabilen bir metrics_url verin"
			}
			rn.warn(w)
			rn.metricsURL = ""
		}
	}
	res.ServerVersion, res.CacheConfig = serverInfo(ctx, rn.client, rn.root, rn.metricsURL, rn.auth)
	rn.run.update(func() { rn.run.Resolved = res; rn.run.Progress = Progress{Phase: "kalibrasyon"} })
	if err := rn.checkLength(maxLen); err != nil {
		return err
	}
	rn.setupGPU(ctx)
	if err := rn.calibrate(ctx); err != nil {
		return err
	}
	rn.pcal = rn.run.Calibration
	if sh := rn.share; sh != nil { // word counts from one calibration, so every target gets the same texts
		if rn.idx == sh.owner {
			sh.publish(rn.pcal)
		}
		select {
		case <-sh.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
		rn.pcal = sh.cal
	}

	rn.t0 = time.Now()
	tctx, stopTele := context.WithCancel(ctx)
	defer stopTele()
	rn.lag.t0 = rn.t0
	go rn.lag.run(tctx)
	go rn.telemetryLoop(tctx)

	if load.Warmup > 0 {
		rn.run.update(func() { rn.run.Progress = Progress{Phase: "ısınma", Total: total, Of: load.Warmup} })
		pool, err := rn.buildPool(load.Warmup)
		if err != nil {
			return err
		}
		var wg sync.WaitGroup
		for _, rq := range pool {
			wg.Add(1)
			go func(rq Req) { defer wg.Done(); rn.send(ctx, rq, rn.ignoreEOS, time.Time{}) }(rq)
		}
		wg.Wait()
	}
	var windows [][2]time.Time // each level's [start, end], for the delayed Prometheus query
	// runLevel measures one stage (mult × the usual request count) and appends it to the run.
	runLevel := func(level float64, mult int) (Stage, error) {
		n, first := load.RequestsPerStage, 0
		if load.Mode == "concurrency" {
			level = math.Max(1, math.Round(level))
			// one unmeasured warmup request per worker (its first), and at least 4 measured requests per
			// worker so the start-up and the drain at the end are a small part of the level (runtime
			// ≈ (n/level + 1) request durations, so high levels stay short)
			n, first = max(n, int(level)*4), int(level)
		}
		n *= mult
		rn.stageRand(level)
		reqs, err := rn.buildPool(n + first)
		if err != nil {
			return Stage{}, err
		}
		rn.run.update(func() {
			rn.run.Progress = Progress{Phase: "ölçüm", Stage: len(windows) + 1, Total: total, Level: level, Of: reqCount(reqs)}
		})
		warm := int(level) // ponytail: rate mode pre-opens ~2s of arrivals worth of connections; tune if bursts are larger
		if load.Mode == "rate" {
			warm = min(load.MaxConcurrency, max(8, int(math.Ceil(level*2))))
		}
		rn.prewarm(ctx, warm)
		m0 := rn.scrapeNow(ctx)
		w0 := time.Now()
		results := rn.runStage(ctx, level, reqs)
		w1 := time.Now()
		if ctx.Err() != nil {
			return Stage{}, ctx.Err()
		}
		m1 := rn.scrapeNow(ctx)
		s := rn.summarizeStage(level, results)
		workloadStage(cfg, &s, results) // by_model, tool_call_pct (workload.go)
		s.ByTurn = byTurn(results)
		s.TStart, s.TEnd = round(w0.Sub(rn.t0).Seconds(), 1), round(w1.Sub(rn.t0).Seconds(), 1)
		windows = append(windows, [2]time.Time{w0, w1})
		var cpuMean float64
		rn.run.update(func() { s.Client, cpuMean = clientStage(rn.run.Timeseries, rn.lag, s.TStart, s.TEnd) })
		if s.Client != nil && (cpuMean >= cpuWarnPct || s.Client.LagP99 > lagWarnMs) {
			rn.warn(fmt.Sprintf("Seviye %g: istemci doyuma ulaştı, sonuçlar istemci sınırlı olabilir (istemci CPU ort. %%%.0f, zamanlayıcı gecikmesi p99 %.0f ms). "+
				"ibench'i daha güçlü bir makineden çalıştırın ya da yükü düşürün", level, cpuMean, s.Client.LagP99))
		}
		if s.E2E != nil {
			rn.estE2E = time.Duration(s.E2E.P50 * float64(time.Millisecond))
		}
		s.Server = serverDelta(m0, m1)
		// /metrics behind a multi-replica Service answers from a random pod, and a shared server has other
		// traffic: then the counters do not match what ibench sent and the breakdown would be wrong.
		if d := counterDelta(m0, m1, "vllm:e2e_request_latency_seconds_count"); s.Server != nil && d != nil {
			if sent := float64(len(results)); *d == 0 && rn.cfg.itemsAPI() {
				s.Server = nil // the server does not count embedding/rerank requests in this histogram: no breakdown, nothing wrong
			} else if *d < 0 || math.Abs(*d-sent) > math.Max(0.1*sent, 2) {
				rn.warn(fmt.Sprintf("Seviye %g: vLLM /metrics %.0f biten istek saydı, ibench %d istek gönderdi; metrikler büyük olasılıkla "+
					"birden çok pod'dan geliyor ya da başka trafik içeriyor. Bu seviyenin sunucu kırılımı atlandı "+
					"(endpoint.metrics_url'i tek bir pod'a yöneltin)", level, *d, len(results)))
				s.Server = nil
			}
		}
		if s.Server != nil {
			rn.run.update(func() {
				var kv, wait, runn []float64
				for _, p := range rn.run.Timeseries {
					if p.T < s.TStart || p.T > s.TEnd {
						continue
					}
					if p.KV != nil {
						kv = append(kv, *p.KV)
					}
					if p.Waiting != nil {
						wait = append(wait, *p.Waiting)
					}
					if p.Running != nil {
						runn = append(runn, *p.Running)
					}
				}
				if len(kv) > 0 {
					s.Server.KVMax, s.Server.KVMean = ptr(maxOf(kv)), ptr(round(mean(kv), 1))
				}
				if len(wait) > 0 {
					s.Server.WaitingMax = ptr(maxOf(wait))
				}
				if len(runn) > 0 {
					s.Server.RunningMax = ptr(maxOf(runn))
				}
			})
		}
		networkShare(&s)
		for _, w := range stageWarnings(cfg, rn.run.Calibration, &s, results) { // quality.go
			rn.warn(w)
		}
		if rn.smi != nil {
			s.GPU = rn.smiStage(w0, w1)
		}
		rn.run.update(func() { rn.run.Stages = append(rn.run.Stages, s) })
		rn.save(rn.run)
		return s, nil
	}
	if load.Search != nil {
		sr, err := searchLevels(*load.Search, load.Mode == "concurrency", func(level float64, confirm bool) (bool, error) {
			mult := 1
			if confirm {
				mult = 2
			}
			s, err := runLevel(level, mult)
			return meetsSLO(&s, cfg.SLO), err
		})
		rn.run.update(func() { rn.run.Search = sr })
		if err != nil {
			return err
		}
	} else {
		for _, level := range load.Levels {
			if _, err := runLevel(level, 1); err != nil {
				return err
			}
		}
	}
	if rn.prom != nil {
		// A DCGM sample reaches Prometheus one exporter interval (default 30 s) plus one scrape interval
		// late, so a window queried right at its end misses its newest part. Wait once, then query all levels.
		const promLag = 45 * time.Second
		rn.run.update(func() { rn.run.Progress.Phase = "GPU metrikleri bekleniyor" })
		select {
		case <-time.After(time.Until(windows[len(windows)-1][1].Add(promLag))):
		case <-ctx.Done():
			return ctx.Err()
		}
		for i, w := range windows {
			if rn.prom == nil { // gpuStage turned Prometheus off after an error (and warned)
				break
			}
			g := rn.gpuStage(ctx, w[0], w[1])
			rn.run.update(func() { rn.run.Stages[i].GPU = g })
		}
	}
	if w := capacityGapWarning(rn.run); w != "" {
		rn.warn(w)
	}
	rn.run.update(func() { rn.run.Progress.Phase = "bitti" })
	return nil
}
