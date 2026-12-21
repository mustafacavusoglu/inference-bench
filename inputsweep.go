package main

// Input-length sweep: dataset.input_tokens_sweep [2048, 8192, 32768] becomes a multi-target run, one target
// per input length with the same endpoint and load, so the comparison report shows where the KV cache runs out.

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
)

// inputSweepTargets turns dataset.input_tokens_sweep into target objects for parseMulti: the shared config
// with dataset.input_tokens set, named "giriş <n>", in increasing order. It removes the list from shared.
// nil, nil: the config has no sweep.
func inputSweepTargets(shared map[string]any) ([]any, error) {
	ds, _ := shared["dataset"].(map[string]any)
	raw, has := ds["input_tokens_sweep"]
	if !has {
		return nil, nil
	}
	if _, multi := shared["targets"]; multi {
		return nil, errors.New("dataset.input_tokens_sweep ve targets birlikte kullanılamaz")
	}
	if t, _ := ds["type"].(string); t != "" && t != "synthetic" {
		return nil, errors.New("dataset.input_tokens_sweep yalnız sentetik veri setiyle (dataset.type \"synthetic\") kullanılır")
	}
	list, _ := raw.([]any)
	if len(list) == 0 || len(list) > maxReportRuns {
		return nil, fmt.Errorf("dataset.input_tokens_sweep 1–%d değer olmalı (karşılaştırma raporu sınırı)", maxReportRuns)
	}
	var lens []int
	seen := map[int]bool{}
	for _, v := range list {
		num, _ := v.(json.Number)
		n, err := strconv.Atoi(num.String())
		if err != nil || n < 1 || n > 1_000_000 || seen[n] {
			return nil, fmt.Errorf("dataset.input_tokens_sweep: geçersiz ya da tekrar eden değer %v (1–1000000 arası tam sayılar)", v)
		}
		seen[n] = true
		lens = append(lens, n)
	}
	sort.Ints(lens)
	ds = mergeJSON(ds, nil)
	delete(ds, "input_tokens_sweep")
	shared["dataset"] = ds
	targets := make([]any, len(lens))
	for i, n := range lens {
		targets[i] = map[string]any{"name": fmt.Sprintf("giriş %d", n), "endpoint": map[string]any{},
			"dataset": map[string]any{"input_tokens": json.Number(strconv.Itoa(n))}}
	}
	return targets, nil
}
