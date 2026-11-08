package main

// Local GPU telemetry: samples nvidia-smi once per second. Used when no Prometheus/DCGM
// is available (single machine, docker/podman, WSL, laptop). Output matches the DCGM path:
// mean utilisation over GPUs, summed memory and summed power, so reports are identical.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const smiQuery = "utilization.gpu,memory.used,power.draw"

type smiSample struct {
	T      time.Time
	GPUs   int
	Util   float64 // mean over GPUs, %
	MemMiB float64 // sum over GPUs
	PowerW float64 // sum over GPUs; NaN when any GPU does not report power
}

// parseSMI parses `nvidia-smi --query-gpu=utilization.gpu,memory.used,power.draw --format=csv,noheader,nounits`.
func parseSMI(out string) (smiSample, error) {
	var s smiSample
	var power float64
	powerN := 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 3 {
			return s, fmt.Errorf("beklenmeyen nvidia-smi çıktısı: %q", line)
		}
		u, err1 := strconv.ParseFloat(strings.TrimSpace(f[0]), 64)
		m, err2 := strconv.ParseFloat(strings.TrimSpace(f[1]), 64)
		if err1 != nil || err2 != nil {
			return s, fmt.Errorf("nvidia-smi değeri okunamadı: %q", line)
		}
		s.GPUs++
		s.Util += u
		s.MemMiB += m
		if p, err := strconv.ParseFloat(strings.TrimSpace(f[2]), 64); err == nil { // "[N/A]" on some GPUs
			power += p
			powerN++
		}
	}
	if s.GPUs == 0 {
		return s, errors.New("nvidia-smi hiç GPU döndürmedi")
	}
	s.Util /= float64(s.GPUs)
	s.PowerW = math.NaN()
	if powerN == s.GPUs {
		s.PowerW = power
	}
	return s, nil
}

func smiOnce(ctx context.Context) (smiSample, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu="+smiQuery, "--format=csv,noheader,nounits").Output()
	if err != nil {
		return smiSample{}, fmt.Errorf("nvidia-smi çalışmadı: %w", err)
	}
	s, err := parseSMI(string(out))
	s.T = time.Now()
	return s, err
}

type smiSampler struct {
	mu      sync.Mutex
	samples []smiSample
	gpus    int
}

// newSMISampler checks that nvidia-smi works and records the first sample.
func newSMISampler(ctx context.Context) (*smiSampler, error) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, errors.New("nvidia-smi bulunamadı")
	}
	s, err := smiOnce(ctx)
	if err != nil {
		return nil, err
	}
	return &smiSampler{samples: []smiSample{s}, gpus: s.GPUs}, nil
}

func (g *smiSampler) loop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if s, err := smiOnce(ctx); err == nil {
			g.mu.Lock()
			g.samples = append(g.samples, s)
			g.mu.Unlock()
		}
	}
}

// window returns the samples taken in [start, end].
func (g *smiSampler) window(start, end time.Time) []smiSample {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []smiSample
	for _, s := range g.samples {
		if !s.T.Before(start) && !s.T.After(end) {
			out = append(out, s)
		}
	}
	return out
}

// smiStats reduces samples to the per-stage GPU numbers; nil when there are none (stage shorter than one tick).
func smiStats(pts []smiSample) *GPUStats {
	if len(pts) == 0 {
		return nil
	}
	var util, mem, pw []float64
	for _, p := range pts {
		util = append(util, p.Util)
		mem = append(mem, p.MemMiB/1024)
		if !math.IsNaN(p.PowerW) {
			pw = append(pw, p.PowerW)
		}
	}
	g := &GPUStats{UtilMean: round(mean(util), 1), UtilMax: round(maxOf(util), 1), MemMaxGB: ptr(round(maxOf(mem), 1))}
	if len(pw) > 0 {
		g.PowerMean = ptr(round(mean(pw), 1))
	}
	return g
}

// smiStage computes the stage stats and appends the samples to the run's GPU timeline.
func (rn *Runner) smiStage(start, end time.Time) *GPUStats {
	pts := rn.smi.window(start, end)
	if len(pts) == 0 {
		return nil
	}
	series := make([]GPUPoint, 0, len(pts))
	for _, p := range pts {
		gp := GPUPoint{T: round(p.T.Sub(rn.t0).Seconds(), 1), Util: ptr(round(p.Util, 1)), MemGB: ptr(round(p.MemMiB/1024, 1))}
		if !math.IsNaN(p.PowerW) {
			gp.PowerW = ptr(round(p.PowerW, 1))
		}
		series = append(series, gp)
	}
	rn.run.update(func() { rn.run.GPUSeries = append(rn.run.GPUSeries, series...) })
	return smiStats(pts)
}
