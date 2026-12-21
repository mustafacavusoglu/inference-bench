package main

// Multi-turn chat sessions (dataset.type "multiturn"). A worker runs whole sessions: turn k sends the full
// history (every earlier user message and the assistant text really received) plus a new user message.
// Every turn is one request in the stage statistics; stages[].by_turn splits TTFT and input size by turn.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

// TurnStats is one turn of the sessions of a stage (warmup requests left out, like in the stage).
type TurnStats struct {
	Turn         int     `json:"turn"`
	Requests     int     `json:"requests"`
	OK           int     `json:"ok"`
	TTFT         *Dist   `json:"ttft"`
	InTokensMean float64 `json:"in_tokens_mean"` // from usage; 0 when the server sent none
}

func validateSession(c Config) error {
	d := c.Dataset
	switch {
	case len(d.InputTokensSweep) > 0:
		return errors.New("dataset.input_tokens_sweep yalnız targets olmayan bir config'in üst düzeyinde kullanılabilir")
	case d.Type == "multiturn" && (d.Turns < 1 || d.Turns > 50):
		return errors.New("dataset.turns 1-50 olmalı")
	case d.ThinkTimeMs < 0 || d.ThinkTimeMs > 600_000:
		return errors.New("dataset.think_time_ms 0-600000 olmalı")
	}
	return nil
}

// sessionPool makes enough sessions for n requests (turns each). Only turn 1 gets the nonce: it keeps the
// sessions apart in the prefix cache, while a later turn may legitimately reuse its own session's prefix.
func (rn *Runner) sessionPool(n int) []Req {
	ds := rn.cfg.Dataset
	var prefix []Message
	if ds.SharedPrefixTokens > 0 {
		prefix = []Message{{"system", rn.words(rn.wordsFor(ds.SharedPrefixTokens))}}
	}
	length := func(mu int, sd float64) int { return max(1, int(math.Round(rn.rnd.NormFloat64()*sd+float64(mu)))) }
	pool := make([]Req, 0, (n+ds.Turns-1)/ds.Turns)
	for len(pool)*ds.Turns < n {
		msgs := append(append([]Message{}, prefix...), Message{"user", rn.words(max(1, rn.wordsFor(length(ds.InputTokens, ds.InputStd))-nonceWords))})
		s := Req{Messages: rn.withNonce(msgs), MaxTokens: length(ds.OutputTokens, ds.OutputStd), Turn: 1}
		for k := 2; k <= ds.Turns; k++ {
			// a later message adds no new chat-template overhead of the request, so no OverheadTokens here
			w := max(1, int(math.Round(float64(length(ds.InputTokens, ds.InputStd))/rn.run.Calibration.TokensPerWord)))
			s.Later = append(s.Later, Req{Messages: []Message{{"user", rn.words(w)}}, MaxTokens: length(ds.OutputTokens, ds.OutputStd), Turn: k})
		}
		pool = append(pool, s)
	}
	return pool
}

// reqCount is the number of requests in reqs: a session counts each of its turns.
func reqCount(reqs []Req) (n int) {
	for _, r := range reqs {
		n += 1 + len(r.Later)
	}
	return
}

// sendJob sends one request, or a whole session turn by turn. send does one request (it may wait for a
// rate-mode slot; false = stopped). Only the first request of the job can be the warmup request. A failed
// turn ends its session: the history for the next turn is missing.
func (rn *Runner) sendJob(ctx context.Context, rq Req, arrival time.Time, warm bool, send func(Req, time.Time) (Result, bool), done func(Result)) {
	think := time.Duration(rn.cfg.Dataset.ThinkTimeMs * float64(time.Millisecond))
	cur := rq
	for k := 0; ; k++ {
		r, ok := send(cur, arrival)
		if !ok {
			return
		}
		r.Warm = warm && k == 0
		done(r)
		if !r.OK || k == len(rq.Later) {
			return
		}
		if think > 0 {
			select {
			case <-time.After(think):
			case <-ctx.Done():
				return
			}
		}
		next, n := rq.Later[k], len(cur.Messages)
		cur = Req{Messages: append(append(cur.Messages[:n:n], Message{"assistant", r.Text}), next.Messages...), MaxTokens: next.MaxTokens, Turn: next.Turn}
		if !arrival.IsZero() {
			arrival = time.Now() // rate mode: a later turn arrives when the user has read and typed
		}
	}
}

// byTurn splits the measured requests of a stage by session turn; nil when the stage has no sessions.
func byTurn(res []Result) []TurnStats {
	type acc struct {
		req, ok  int
		ttft, in []float64
	}
	m := map[int]*acc{}
	for _, r := range res {
		if r.Turn == 0 || r.Warm {
			continue
		}
		a := m[r.Turn]
		if a == nil {
			a = &acc{}
			m[r.Turn] = a
		}
		a.req++
		if !r.OK {
			continue
		}
		a.ok++
		a.ttft = append(a.ttft, ms(r.First.Sub(r.Arrival)))
		if r.In >= 0 {
			a.in = append(a.in, float64(r.In))
		}
	}
	out := make([]TurnStats, 0, len(m))
	for t, a := range m {
		ts := TurnStats{Turn: t, Requests: a.req, OK: a.ok, TTFT: dist(a.ttft)}
		if len(a.in) > 0 {
			ts.InTokensMean = round(mean(a.in), 1)
		}
		out = append(out, ts)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Turn < out[j].Turn })
	if len(out) == 0 {
		return nil
	}
	return out
}

var errSkipped = errors.New("atlandı")

// checkLength warns when the longest request may not fit max_model_len. A target of an input-length sweep
// that cannot fit is skipped (errSkipped) instead, so the other lengths of the sweep still run.
func (rn *Runner) checkLength(maxLen *int) error {
	ds := rn.cfg.Dataset
	if maxLen == nil || (ds.Type != "synthetic" && ds.Type != "multiturn") {
		return nil
	}
	need, what := rn.cfg.tokensNeeded(), "Giriş+çıkış" // embeddings/rerank: no output tokens (embed.go)
	if ds.Type == "multiturn" {
		need, what = ds.SharedPrefixTokens+ds.Turns*(ds.InputTokens+ds.OutputTokens), fmt.Sprintf("Son turda geçmiş+çıkış (%d tur)", ds.Turns)
	}
	if need <= *maxLen {
		return nil
	}
	if g := rn.run.Group; g != nil && g.Sweep == "input_tokens" {
		rn.warn(fmt.Sprintf("Giriş uzunluğu %d atlandı: giriş+çıkış (%d) max_model_len (%d) değerine sığmıyor", ds.InputTokens, need, *maxLen))
		return errSkipped
	}
	rn.warn(fmt.Sprintf("%s (%d) max_model_len (%d) değerini aşıyor; istekler reddedilebilir", what, need, *maxLen))
	return nil
}
