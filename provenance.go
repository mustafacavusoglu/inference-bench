package main

// Run provenance: free-form labels, ibench/client info and what the vLLM server says about itself
// (version, KV cache configuration), so two run files can be compared without guessing the setup.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type ClientInfo struct {
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	CPUs     int    `json:"cpus"`
	Hostname string `json:"hostname"`
}

func clientInfo() *ClientInfo {
	h, _ := os.Hostname()
	return &ClientInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Hostname: h}
}

const (
	maxLabels     = 20
	maxLabelValue = 120
)

var labelKey = regexp.MustCompile(`^[a-z0-9_.-]{1,40}$`)

// validateLabels checks config.labels: at most 20 keys, keys [a-z0-9_.-]{1,40}, values up to 120 characters.
func validateLabels(m map[string]string) error {
	if len(m) > maxLabels {
		return fmt.Errorf("labels en fazla %d etiket içerebilir (%d verildi)", maxLabels, len(m))
	}
	for k, v := range m {
		if !labelKey.MatchString(k) {
			return fmt.Errorf("labels: geçersiz anahtar %q (yalnız a-z 0-9 _ . - ve 1-40 karakter)", k)
		}
		if utf8.RuneCountInString(v) > maxLabelValue || strings.IndexFunc(v, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029
		}) >= 0 {
			return fmt.Errorf("labels: %s değeri geçersiz (en fazla %d karakter, satır sonu/kontrol karakteri yok)", k, maxLabelValue)
		}
	}
	return nil
}

var promLabel = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)
var promUnescape = strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n")

// cacheConfigFrom reads the labels of the vllm:cache_config_info line (block_size, num_gpu_blocks,
// gpu_memory_utilization, ...). nil when the server does not export it.
func cacheConfigFrom(metrics string) map[string]string {
	for _, line := range strings.Split(metrics, "\n") {
		if !strings.HasPrefix(line, "vllm:cache_config_info{") {
			continue
		}
		out := map[string]string{}
		for _, m := range promLabel.FindAllStringSubmatch(line, 64) {
			if v := promUnescape.Replace(m[2]); v != "" && len(out) < 32 && len(m[1]) <= 40 {
				out[m[1]] = truncRunes(v, maxLabelValue)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// serverInfo asks the vLLM server for its version (GET /version) and KV cache configuration
// (/metrics). Both are optional: every error is ignored.
func serverInfo(ctx context.Context, c *http.Client, root, metricsURL string, auth reqAuth) (version string, cache map[string]string) {
	get := func(u string, auth reqAuth, limit int64) ([]byte, error) {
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
			return nil, errors.New(resp.Status)
		}
		return io.ReadAll(io.LimitReader(resp.Body, limit))
	}
	if b, err := get(root+"/version", auth, 4<<10); err == nil {
		var v struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(b, &v) == nil {
			version = truncRunes(strings.TrimSpace(v.Version), 80)
		}
	}
	if metricsURL != "" {
		if b, err := get(metricsURL, metricsAuth(root, metricsURL, auth), 32<<20); err == nil {
			cache = cacheConfigFrom(string(b))
		}
	}
	return
}
