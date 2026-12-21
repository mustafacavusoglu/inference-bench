package main

// Network and client health: an RTT/connect probe before the load starts, and a per-second sampler
// (process CPU, wire bytes, timer lag) that shows whether ibench itself limited a result.

import (
	"context"
	"crypto/tls"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// NetworkProbe is the cost of reaching the endpoint (resolved.network). Not a bandwidth test.
type NetworkProbe struct {
	RTTMin    float64 `json:"rtt_ms_min"`
	RTTP50    float64 `json:"rtt_ms_p50"`
	RTTP95    float64 `json:"rtt_ms_p95"`
	ConnectMs float64 `json:"connect_ms"` // TCP + TLS handshake of a fresh connection (to the proxy when HTTPS_PROXY is set)
	Samples   int     `json:"samples"`
}

// ClientStats is the per-stage maximum of the client sampler (stages[].client).
type ClientStats struct {
	CPUMax    float64 `json:"cpu_pct_max"` // % of the CPU cores available to ibench
	RxMbpsMax float64 `json:"rx_mbps_max"` // wire megabits per second, received
	TxMbpsMax float64 `json:"tx_mbps_max"`
	LagP99    float64 `json:"lag_ms_p99"` // how late a 100 ms timer fires
}

const (
	probeRequests = 10
	cpuWarnPct    = 85.0 // stage mean client CPU at or above this = client-limited
	lagWarnMs     = 50.0
)

// pctile is the nearest-rank percentile of a non-empty slice.
func pctile(xs []float64, p float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return s[int(math.Round(p/100*float64(len(s)-1)))]
}

// timedGet is one small GET of /v1/models; any HTTP status counts (a 401 still crossed the network).
func timedGet(ctx context.Context, c *http.Client, root string, auth reqAuth, tr *httptrace.ClientTrace) (time.Duration, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if tr != nil {
		ctx = httptrace.WithClientTrace(ctx, tr)
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", root+"/v1/models", nil)
	t := time.Now()
	resp, err := c.Do(withAuth(req, auth))
	if err != nil {
		return 0, false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	return time.Since(t), true
}

// probeNetwork measures RTT with small GETs on a warm keep-alive connection, and the connect time of
// fresh connections. Returns nil when the endpoint does not answer.
func probeNetwork(ctx context.Context, c *http.Client, ep Endpoint, root string, auth reqAuth) *NetworkProbe {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	timedGet(ctx, c, root, auth, nil) // opens the keep-alive connection; that time is connect, not RTT
	var rtts []float64
	for i := 0; i < probeRequests; i++ {
		if d, ok := timedGet(ctx, c, root, auth, nil); ok {
			rtts = append(rtts, ms(d))
		}
	}
	if len(rtts) == 0 {
		return nil
	}
	np := &NetworkProbe{RTTMin: round(pctile(rtts, 0), 2), RTTP50: round(pctile(rtts, 50), 2), RTTP95: round(pctile(rtts, 95), 2), Samples: len(rtts)}
	var conns []float64
	for i := 0; i < 3; i++ {
		cl := newClient(ep, 1, 10*time.Second)
		cl.Transport.(*http.Transport).DisableKeepAlives = true // every request dials
		ct := &connTimer{}
		if _, ok := timedGet(ctx, cl, root, auth, ct.trace()); ok && ct.total() > 0 {
			conns = append(conns, ms(ct.total()))
		}
	}
	if len(conns) > 0 {
		np.ConnectMs = round(pctile(conns, 50), 2)
	}
	return np
}

// connTimer times the TCP and TLS handshake of one request. The dialer may race several addresses
// (IPv4/IPv6): the first start and the first successful finish count.
type connTimer struct {
	mu               sync.Mutex
	tcp0, tls0       time.Time
	tcp, tlsT        time.Duration
	tcpDone, tlsDone bool
}

func (t *connTimer) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.tcp0.IsZero() {
				t.tcp0 = time.Now()
			}
		},
		ConnectDone: func(_, _ string, err error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if err == nil && !t.tcpDone {
				t.tcpDone, t.tcp = true, time.Since(t.tcp0)
			}
		},
		TLSHandshakeStart: func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.tls0 = time.Now()
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if err == nil && !t.tlsDone {
				t.tlsDone, t.tlsT = true, time.Since(t.tls0)
			}
		},
	}
}

func (t *connTimer) total() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tcp + t.tlsT
}

// ---------------------------------------------------------------- client sampler

// wireCounter counts the bytes that cross the sockets of the load client (TLS included), per runner.
// It wraps the dialed net.Conn, so the cost is one atomic add per socket Read/Write, nothing per request.
type wireCounter struct{ rx, tx atomic.Int64 }

type countConn struct {
	net.Conn
	w *wireCounter
}

func (c countConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.w.rx.Add(int64(n))
	return n, err
}

func (c countConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.w.tx.Add(int64(n))
	return n, err
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (w *wireCounter) wrap(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return countConn{c, w}, nil
	}
}

// cpuSeconds is the user+system CPU time of this process (all threads). Linux and darwin both have Getrusage.
func cpuSeconds() float64 {
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil {
		return 0
	}
	return float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 + float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
}

// clientSampler turns the counters into rates between two calls.
type clientSampler struct {
	wire   *wireCounter
	cores  float64
	t      time.Time
	cpu    float64
	rx, tx int64
}

func newClientSampler(w *wireCounter) *clientSampler {
	// NumCPU is the machine; GOMAXPROCS is lower in a CPU-limited container (Go 1.25+) or when the user set it.
	s := &clientSampler{wire: w, cores: float64(min(runtime.NumCPU(), runtime.GOMAXPROCS(0))), t: time.Now(), cpu: cpuSeconds()}
	s.rx, s.tx = w.rx.Load(), w.tx.Load()
	return s
}

// sample returns the CPU % of the available cores and the wire bits per second since the previous call.
func (s *clientSampler) sample() (cpuPct, rxBps, txBps float64) {
	now, cpu, rx, tx := time.Now(), cpuSeconds(), s.wire.rx.Load(), s.wire.tx.Load()
	if dt := now.Sub(s.t).Seconds(); dt > 0.05 {
		cpuPct, rxBps, txBps = (cpu-s.cpu)/dt/s.cores*100, float64(rx-s.rx)*8/dt, float64(tx-s.tx)*8/dt
	}
	s.t, s.cpu, s.rx, s.tx = now, cpu, rx, tx
	return
}

// lagMeter records how late a 100 ms timer fires: a saturated client (CPU, GC, too many goroutines)
// wakes its timers late, which also delays the arrival times and the token timestamps.
type lagMeter struct {
	t0      time.Time
	mu      sync.Mutex
	samples [][2]float64 // [seconds since t0, lag ms]
	winMax  float64
}

const lagTick = 100 * time.Millisecond

func (l *lagMeter) run(ctx context.Context) {
	next := time.Now().Add(lagTick)
	for ctx.Err() == nil {
		time.Sleep(time.Until(next))
		now := time.Now()
		lag := ms(now.Sub(next))
		l.mu.Lock()
		l.samples = append(l.samples, [2]float64{now.Sub(l.t0).Seconds(), lag})
		l.winMax = max(l.winMax, lag)
		l.mu.Unlock()
		if next = next.Add(lagTick); next.Before(now) { // fell behind: count the lateness once, not on every missed tick
			next = now.Add(lagTick)
		}
	}
}

// takeMax is the largest lag since the previous call.
func (l *lagMeter) takeMax() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.winMax
	l.winMax = 0
	return m
}

func (l *lagMeter) p99(from, to float64) (float64, bool) {
	l.mu.Lock()
	var xs []float64
	for _, s := range l.samples {
		if s[0] >= from && s[0] <= to {
			xs = append(xs, s[1])
		}
	}
	l.mu.Unlock()
	if len(xs) == 0 {
		return 0, false
	}
	return pctile(xs, 99), true
}

// clientStage summarises the telemetry points (and the lag samples) of one stage window. It also returns
// the mean client CPU %, which decides the saturation warning. nil when no sample fell into the window.
func clientStage(ts []TSPoint, lag *lagMeter, from, to float64) (*ClientStats, float64) {
	var cs ClientStats
	var cpuSum float64
	n := 0
	for _, p := range ts {
		if p.T < from || p.T > to || p.CPU == nil {
			continue
		}
		n++
		cpuSum += *p.CPU
		cs.CPUMax = max(cs.CPUMax, *p.CPU)
		cs.RxMbpsMax = max(cs.RxMbpsMax, *p.RxBps/1e6)
		cs.TxMbpsMax = max(cs.TxMbpsMax, *p.TxBps/1e6)
	}
	if n == 0 {
		return nil, 0
	}
	if v, ok := lag.p99(from, to); ok {
		cs.LagP99 = v
	}
	cs.CPUMax, cs.RxMbpsMax, cs.TxMbpsMax, cs.LagP99 = round(cs.CPUMax, 1), round(cs.RxMbpsMax, 3), round(cs.TxMbpsMax, 3), round(cs.LagP99, 1)
	return &cs, cpuSum / float64(n)
}

// networkShare sets stage.network_ms: the part of the TTFT spent outside vLLM (network, Route/gateway,
// proxy). The client side is the TTFT counted from the real send (sendTTFT), not from the scheduled
// arrival, so the wait for a max_concurrency slot in rate mode is not counted as network. The server
// side is vLLM's own TTFT. null when the server TTFT is unknown.
func networkShare(s *Stage) {
	if s.Server != nil && s.Server.TTFTms != nil && s.TTFT != nil {
		s.NetworkMs = ptr(round(max(0, s.sendTTFT-*s.Server.TTFTms), 1))
	}
}
