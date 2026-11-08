package main

import (
	"math"
	"testing"
	"time"
)

func TestParseSMI(t *testing.T) {
	// two GPUs: mean util, summed memory and power
	s, err := parseSMI("40, 1024, 100.5\n60, 2048, 50.0\n")
	if err != nil {
		t.Fatal(err)
	}
	if s.GPUs != 2 || s.Util != 50 || s.MemMiB != 3072 || s.PowerW != 150.5 {
		t.Fatalf("%+v", s)
	}
	// power not reported (e.g. some laptop/vGPU): power is NaN, the rest still works
	s, err = parseSMI("12, 500, [N/A]\n")
	if err != nil || s.GPUs != 1 || s.Util != 12 || !math.IsNaN(s.PowerW) {
		t.Fatalf("%+v %v", s, err)
	}
	for _, bad := range []string{"", "\n", "garbage", "a, b, c"} {
		if _, err := parseSMI(bad); err == nil {
			t.Fatalf("%q must be rejected", bad)
		}
	}
}

func TestSMIStatsAndWindow(t *testing.T) {
	t0 := time.Now()
	g := &smiSampler{samples: []smiSample{
		{T: t0.Add(-time.Second), GPUs: 1, Util: 5, MemMiB: 1024, PowerW: 10}, // before the stage
		{T: t0.Add(1 * time.Second), GPUs: 1, Util: 40, MemMiB: 2048, PowerW: 100},
		{T: t0.Add(2 * time.Second), GPUs: 1, Util: 80, MemMiB: 3072, PowerW: math.NaN()},
		{T: t0.Add(9 * time.Second), GPUs: 1, Util: 1, MemMiB: 1024, PowerW: 10}, // after the stage
	}}
	pts := g.window(t0, t0.Add(3*time.Second))
	st := smiStats(pts)
	if len(pts) != 2 || st == nil {
		t.Fatalf("window %d %v", len(pts), st)
	}
	if st.UtilMean != 60 || st.UtilMax != 80 || *st.MemMaxGB != 3 || st.PowerMean == nil || *st.PowerMean != 100 {
		t.Fatalf("%+v", st)
	}
	if smiStats(nil) != nil {
		t.Fatal("no samples must give nil stats")
	}
}
