package main

// Measurement quality: warnings for a stage whose numbers are right but easy to misread, because the
// conditions of the measurement were not the ones the reader assumes.

import (
	"fmt"
	"math"
	"regexp"
	"time"
)

const (
	rateSpanMin     = 3.0  // rate mode: send for at least this many request durations
	prefixHitMargin = 10.0 // prefix cache hits (points) allowed above the share of the chat template
)

func stageWarnings(cfg Config, cal *Calibration, s *Stage, res []Result) (out []string) {
	warmFail, warmErr := 0, ""
	var first, last time.Time
	for _, r := range res {
		if r.Warm && !r.OK {
			warmFail, warmErr = warmFail+1, r.Err
		}
		if first.IsZero() || r.Arrival.Before(first) {
			first = r.Arrival
		}
		if r.Arrival.After(last) {
			last = r.Arrival
		}
	}
	if warmFail > 0 {
		out = append(out, fmt.Sprintf("Seviye %g: %d ısınma isteği başarısız oldu ve hata sayısına girmedi (ör. %.120s)", s.Level, warmFail, warmErr))
	}
	// Rate mode: a stage that stops sending before a few requests have finished never reaches the steady
	// load, so an overloaded server can still look fine. A stage that fails the SLO anyway misleads nobody, and
	// there E2E grows with the queue, so no duration would ever be long enough.
	if cfg.Load.Mode == "rate" && s.E2E != nil && meetsSLO(s, cfg.SLO) {
		if span, need := last.Sub(first).Seconds(), rateSpanMin*s.E2E.P50/1000; span < need {
			out = append(out, fmt.Sprintf("Seviye %g istek/s: istekler yalnız %.1f sn boyunca gönderildi, bir istek ise %.1f sn sürüyor. Sunucu kararlı yüke ulaşmadan aşama bitti; "+
				"gecikme ve SLO sonucu gerçekte olduğundan iyi görünebilir. load.min_duration_s değerini en az %.0f yapın", s.Level, span, s.E2E.P50/1000, math.Ceil(2*need)))
		}
	}
	// Synthetic and ShareGPT prompts start with random words, so only the chat template may hit the prefix
	// cache. More hits mean the same prompts were sent before (a fixed seed), and TTFT has no prefill in it.
	if t := cfg.Dataset.Type; (t == "synthetic" || t == "sharegpt") && cfg.Dataset.SharedPrefixTokens == 0 && cal != nil &&
		s.Server != nil && s.Server.PrefixHit != nil && s.Server.prefixStage && s.InTokensMean > 0 {
		if hit := *s.Server.PrefixHit; hit > max(0, cal.OverheadTokens)/s.InTokensMean*100+prefixHitMargin {
			out = append(out, fmt.Sprintf("Seviye %g: istemlerin %%%.0f'i vLLM prefix cache'inden geldi; prefill atlandığı için TTFT olduğundan düşük görünüyor. "+
				"Büyük olasılıkla aynı seed ile tekrar ölçüldü: config'ten seed'i kaldırın ya da vLLM'i yeniden başlatın", s.Level, hit))
		}
	}
	return
}

// capacityGapWarning: the SLO capacity is the highest level that meets the SLO, even when a lower level does
// not. That happens with noise, so the reader must know that the number is not backed by the levels below it.
func capacityGapWarning(r *Run) string {
	rec := recommend(r)
	if rec == nil {
		return ""
	}
	for i := range r.Stages {
		if s := &r.Stages[i]; s.Level < rec.Level && !meetsSLO(s, r.Config.SLO) {
			return fmt.Sprintf("SLO kapasitesi %g görünüyor ama daha düşük olan %g seviyesi SLO'yu karşılamadı: ölçüm gürültülü olabilir. "+
				"Bu sayıyı kullanmadan önce testi daha çok istekle tekrarlayın", rec.Level, s.Level)
		}
	}
	return ""
}

// Versions before 0.4.1 left warmup requests out of req/s, input tok/s and items/s, so these are up to 20% too
// low there. Items/s is the gate of embeddings and rerank: against such a run a real drop would pass.
// web/report.html has the same rule (oldRates); keep them in step.
var oldRatesVersion = regexp.MustCompile(`^v?0\.([0-3](\.\d+)?|4(\.0)?)$`)

const oldRatesReason = "run'lardan yalnız biri 0.4.1 öncesi sürümle ölçülmüş; o sürümlerde öğe/s %20'ye kadar düşüktür. Eski run'ı bu sürümle yeniden ölçün"

// oldRates: r was measured by such a version. A run file without a version is older still; a build without a
// version ("dev") is not judged.
func oldRates(r *Run) bool {
	return r.Resolved != nil && (r.Resolved.IbenchVersion == "" || oldRatesVersion.MatchString(r.Resolved.IbenchVersion))
}
