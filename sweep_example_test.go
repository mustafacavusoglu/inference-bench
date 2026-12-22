package main

import (
	"os"
	"testing"
)

// The shipped example must stay valid: it is what the README tells users to copy.
func TestExampleSweepConfigParses(t *testing.T) {
	b, err := os.ReadFile("sweep.example.json")
	if err != nil {
		t.Fatal(err)
	}
	sc, err := parseSweepConfig(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Variants) != 3 || sc.Variants[0].Name != "max-num-seqs=16" {
		t.Fatalf("%+v", sc.Variants)
	}
}

// And for the multi-target example.
func TestExampleMultiConfigParses(t *testing.T) {
	b, err := os.ReadFile("multi.example.json")
	if err != nil {
		t.Fatal(err)
	}
	mc, ok, err := parseMulti(b)
	if !ok || err != nil || len(mc.Targets) != 2 || mc.Targets[1].SLO.TTFTms != 1500 || mc.Targets[1].SLO.TPOTms != 100 {
		t.Fatal(ok, err, mc)
	}
}

// And for the comparisons example (parseMulti reads no file, so the missing results/ file does not matter here).
func TestExampleComparisonsConfigParses(t *testing.T) {
	b, err := os.ReadFile("comparisons.example.json")
	if err != nil {
		t.Fatal(err)
	}
	mc, ok, err := parseMulti(b)
	if !ok || err != nil || len(mc.Comparisons) != 3 || *mc.Comparisons[2].MaxDrop != 10 {
		t.Fatal(ok, err, mc.Comparisons)
	}
}

// Same for the run config that AGENTS.md tells agents to copy.
func TestExampleRunConfigParses(t *testing.T) {
	b, err := os.ReadFile("config.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if c, err := parseConfig(b); err != nil || c.Endpoint.Type != "url" || len(c.Load.Levels) != 7 {
		t.Fatal(c, err)
	}
}
