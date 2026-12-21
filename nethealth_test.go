package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// One short run against the mock covers the network probe, provenance, client health and network_ms.
func TestNetworkClientProvenanceMock(t *testing.T) {
	srv := httptest.NewServer(newMock("mock-model", 1).handler())
	defer srv.Close()
	r := runAgainst(t, srv.URL, `{"endpoint":{"type":"url","url":"%s"},"labels":{"gpu":"H100","node_arch":"arm64"},
		"dataset":{"input_tokens":100,"output_tokens":20},
		"load":{"levels":[2],"requests_per_stage":40,"warmup":1},
		"prometheus":{"enabled":false},"local_gpu":false}`)
	rs := r.Resolved
	if n := rs.Network; n == nil || n.Samples != probeRequests || n.RTTP50 <= 0 || n.RTTP95 < n.RTTP50 || n.RTTMin > n.RTTP50 || n.ConnectMs <= 0 {
		t.Fatalf("network probe: %+v", rs.Network)
	}
	if rs.IbenchVersion != version || rs.Client == nil || rs.Client.OS == "" || rs.Client.CPUs < 1 || rs.Client.Hostname == "" {
		t.Fatalf("provenance: %+v %+v", rs.IbenchVersion, rs.Client)
	}
	if rs.ServerVersion != "0.0.0-mock" || rs.CacheConfig["block_size"] != "16" || rs.CacheConfig["gpu_memory_utilization"] != "0.9" {
		t.Fatalf("server info: %q %v", rs.ServerVersion, rs.CacheConfig)
	}
	if r.Config.Labels["gpu"] != "H100" {
		t.Fatal("labels not kept in the run config", r.Config.Labels)
	}
	var withClient int
	for _, p := range r.Timeseries {
		if p.CPU != nil {
			withClient++
			if *p.CPU < 0 || p.RxBps == nil || p.TxBps == nil || p.LagMs == nil {
				t.Fatalf("incomplete client point %+v", p)
			}
		}
	}
	if withClient == 0 {
		t.Fatal("no client health in the timeseries")
	}
	s := r.Stages[0]
	if s.Client == nil || s.Client.CPUMax <= 0 || s.Client.RxMbpsMax <= 0 || s.Client.TxMbpsMax <= 0 {
		t.Fatalf("stage client stats: %+v", s.Client)
	}
	if s.NetworkMs == nil || *s.NetworkMs < 0 || *s.NetworkMs > *s.Server.TTFTms+s.TTFT.Mean {
		t.Fatalf("network_ms: %v (server %v)", s.NetworkMs, s.Server)
	}
}

func TestNetworkShare(t *testing.T) {
	s := Stage{TTFT: &Dist{Mean: 300}, sendTTFT: 120, Server: &ServerStats{TTFTms: ptr(100.0)}}
	if networkShare(&s); s.NetworkMs == nil || *s.NetworkMs != 20 {
		t.Fatal("network_ms", s.NetworkMs)
	}
	s = Stage{TTFT: &Dist{Mean: 50}, sendTTFT: 50, Server: &ServerStats{TTFTms: ptr(80.0)}} // server slower than the client: clamp
	if networkShare(&s); s.NetworkMs == nil || *s.NetworkMs != 0 {
		t.Fatal("must clamp at 0", s.NetworkMs)
	}
	s = Stage{TTFT: &Dist{Mean: 50}, sendTTFT: 50, Server: &ServerStats{}} // no server TTFT: unknown
	if networkShare(&s); s.NetworkMs != nil {
		t.Fatal("must be nil without server TTFT")
	}
}

func TestLabelsValidation(t *testing.T) {
	cfg := func(labels string) error {
		_, err := parseConfig([]byte(`{"endpoint":{"type":"url","url":"http://x"},"labels":` + labels + `}`))
		return err
	}
	if err := cfg(`{"gpu":"H100","node_arch":"arm64","a.b-c_d":"x"}`); err != nil {
		t.Fatal(err)
	}
	many := map[string]string{}
	for i := 0; i < 21; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	for name, l := range map[string]string{
		"upper-case key": `{"GPU":"H100"}`,
		"space in key":   `{"a b":"x"}`,
		"empty key":      `{"":"x"}`,
		"long key":       `{"` + strings.Repeat("a", 41) + `":"x"}`,
		"long value":     `{"a":"` + strings.Repeat("x", 121) + `"}`,
		"newline value":  `{"a":"x\ny"}`,
		"not strings":    `{"a":1}`,
	} {
		if cfg(l) == nil {
			t.Error(name, "must be rejected")
		}
	}
	if validateLabels(many) == nil {
		t.Error("21 labels must be rejected")
	}
	delete(many, "k0")
	if err := validateLabels(many); err != nil {
		t.Error("20 labels are allowed:", err)
	}
	if err := cfg(`{"a":"` + strings.Repeat("ş", 120) + `"}`); err != nil {
		t.Error("120 characters (not bytes) are allowed:", err)
	}
}

func TestCacheConfigParse(t *testing.T) {
	m := cacheConfigFrom("# HELP x\nvllm:other 1\n" + `vllm:cache_config_info{block_size="16",cache_dtype="auto",empty="",quoted="a\"b",num_gpu_blocks="3750"} 1` + "\n")
	if m["block_size"] != "16" || m["num_gpu_blocks"] != "3750" || m["quoted"] != `a"b` || m["cache_dtype"] != "auto" {
		t.Fatal(m)
	}
	if _, ok := m["empty"]; ok {
		t.Fatal("empty values are dropped")
	}
	if cacheConfigFrom("vllm:other 1\n") != nil {
		t.Fatal("nil without the info line")
	}
}

// Labels and server-reported strings are data: the report must not let them become markup.
func TestReportLabelsEscaped(t *testing.T) {
	evil := `</script><script>alert(1)</script><img src=x onerror=alert(2)>`
	run := fmt.Sprintf(`{"name":"a","config":{"slo":{"ttft_ms":2000,"tpot_ms":100},"load":{"mode":"concurrency"},"labels":{"gpu":%q}},`+
		`"resolved":{"server_version":%q,"cache_config":{"k":%q}},"stages":[]}`, evil, evil, evil)
	dir := writeFiles(t, map[string]string{"a.json": run})
	b, err := loadRunFile(dir + "/a.json")
	if err != nil {
		t.Fatal(err)
	}
	html := string(renderReport([][]byte{b, b}))
	tmpl := string(mustRead("web/report.html"))
	if strings.Count(html, "</script>") != strings.Count(tmpl, "</script>") || strings.Contains(html, "alert(1)</script>") {
		t.Fatal("labels broke out of the script tag")
	}
	for _, f := range []string{"labelText = run =>", "labelPairs(run).map(esc)"} { // cells are HTML: every label goes through esc()
		if !strings.Contains(tmpl, f) {
			t.Fatalf("report.html lost %q", f)
		}
	}
}

func TestLagMeterAndSampler(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &lagMeter{t0: time.Now()}
	done := make(chan struct{})
	go func() { l.run(ctx); close(done) }()
	w := &wireCounter{}
	cs := newClientSampler(w)
	w.rx.Add(1000)
	w.tx.Add(500)
	x := 0.0
	for end := time.Now().Add(400 * time.Millisecond); time.Now().Before(end); { // burn CPU so the sample is non-zero
		x += 1
	}
	cpu, rx, tx := cs.sample()
	cancel()
	<-done
	if cpu <= 0 || rx <= 0 || tx <= 0 || rx < tx {
		t.Fatal("sampler", cpu, rx, tx, x)
	}
	if v, ok := l.p99(0, 10); !ok || v < 0 || v > 200 {
		t.Fatal("lag p99", v, ok)
	}
}
