package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// samePromptsRun runs a two-target group against two recording mocks and returns, per target, the nonces and
// the texts after the nonce of the first user message of every measured request (calibration has no nonce).
// firstTurn keeps only requests with one message (multiturn: turn 1).
func samePromptsRun(t *testing.T, extra string, parallel bool) (nonces, texts [2][]string, runs [2]Run) {
	t.Helper()
	var seen [2]func() []seenReq
	var urls [2]string
	for i := range 2 {
		urls[i], seen[i] = recordingMock(t)
	}
	cfg := filepath.Join(t.TempDir(), "multi.json")
	os.WriteFile(cfg, []byte(fmt.Sprintf(`{"name":"g","parallel":%v,"targets":[
		{"name":"a","endpoint":{"type":"url","url":"%s"}},{"name":"b","endpoint":{"type":"url","url":"%s"}}],
		"load":{"levels":[1,2],"requests_per_stage":6,"warmup":2},"prometheus":{"enabled":false},"local_gpu":false%s}`,
		parallel, urls[0], urls[1], extra)), 0o644)
	out := filepath.Join(t.TempDir(), "out")
	if c := runCLI(cfg, out, ""); c != 0 {
		t.Fatalf("exit %d", c)
	}
	for i, name := range []string{"a", "b"} {
		readJSON(t, filepath.Join(out, name+".json"), &runs[i])
		if _, err := os.Stat(filepath.Join(out, name+".html")); err != nil {
			t.Error("per-target report:", err)
		}
		for _, q := range seen[i]() {
			if len(q.msgs) != 1 {
				continue
			}
			c, _ := q.msgs[0].Content.(string)
			if n, rest, ok := strings.Cut(c, "\n"); ok {
				nonces[i], texts[i] = append(nonces[i], n), append(texts[i], rest)
			}
		}
	}
	return
}

func sameTexts(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestSamePrompts(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		nonces, texts, runs := samePromptsRun(t, `,"dataset":{"input_tokens":40,"input_std":10,"output_tokens":8}`, parallel)
		if len(texts[0]) < 14 || !sameTexts(texts[0], texts[1]) {
			t.Fatalf("parallel=%v: targets got different texts (%d / %d)", parallel, len(texts[0]), len(texts[1]))
		}
		for _, n := range nonces[0] {
			if slices.Contains(nonces[1], n) {
				t.Fatalf("parallel=%v: nonce %q sent to both targets", parallel, n)
			}
		}
		a, b := runs[0].Group, runs[1].Group
		if !a.SamePrompts || !b.SamePrompts || a.PromptSeed == 0 || a.PromptSeed != b.PromptSeed || runs[0].Resolved.Seed != a.PromptSeed {
			t.Errorf("group: %+v / %+v seed %d", a, b, runs[0].Resolved.Seed)
		}
	}
}

func TestSamePromptsOptOut(t *testing.T) {
	_, texts, runs := samePromptsRun(t, `,"same_prompts":false,"dataset":{"input_tokens":40,"output_tokens":8}`, false)
	if sameTexts(texts[0], texts[1]) || runs[0].Group.SamePrompts || runs[0].Resolved.Seed == runs[1].Resolved.Seed {
		t.Fatal("same_prompts false still sent the same prompts")
	}
}

func TestSamePromptsShareGPTOrder(t *testing.T) {
	_, texts, _ := samePromptsRun(t, `,"dataset":{"type":"sharegpt","output_tokens":8},"load":{"levels":[1],"requests_per_stage":8,"warmup":0}`, false)
	if len(texts[0]) < 8 || !slices.Equal(texts[0], texts[1]) { // level 1: one request at a time, so the order is the send order
		t.Fatalf("ShareGPT order differs:\n%q\n%q", texts[0], texts[1])
	}
}

func TestSamePromptsMultiturn(t *testing.T) {
	_, texts, _ := samePromptsRun(t, `,"dataset":{"type":"multiturn","turns":2,"input_tokens":30,"output_tokens":4}`, true)
	if len(texts[0]) < 4 || !sameTexts(texts[0], texts[1]) {
		t.Fatalf("first-turn texts differ (%d / %d)", len(texts[0]), len(texts[1]))
	}
}

// A target with its own seed leaves the shared prompts.
func TestSamePromptsOwnSeed(t *testing.T) {
	mc, _, err := parseMulti([]byte(`{"seed":7,"targets":[{"endpoint":{"type":"url","url":"http://a"}},
		{"endpoint":{"type":"url","url":"http://b"},"seed":8}]}`))
	if err != nil || !mc.SamePrompts || mc.Seed != 7 {
		t.Fatal(err, mc.SamePrompts, mc.Seed)
	}
	rns := groupRunners(mc, "g", func(i int, cfg Config) *Runner { return NewRunner("x", cfg, t.TempDir(), func(*Run) {}) })
	if a, b := rns[0].run.Group, rns[1].run.Group; !a.SamePrompts || a.PromptSeed != 7 || b.SamePrompts || rns[1].share != nil {
		t.Fatalf("%+v / %+v", a, b)
	}
	if _, _, err := parseMulti([]byte(`{"same_prompts":"yes","targets":[{"endpoint":{"type":"url","url":"http://a"}}]}`)); err == nil {
		t.Fatal("same_prompts must be a bool")
	}
}
