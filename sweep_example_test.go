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
