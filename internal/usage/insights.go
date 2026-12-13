package usage

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"gravitybox-mygo/internal/config"
	"gravitybox-mygo/internal/hud"
)

// InsightModelEntry describes one model's share in the ModelMix or Velocity insights card.
type InsightModelEntry struct {
	Model        string
	DisplayName  string
	ShortName    string
	Tokens       int64
	SharePct     float64
	Requests     int64
	EstimatedUSD float64
	AvgTPS       float64
	MedianTTFT   float64
	SampleCount  int64
}

// InsightDimension represents one axis in the Developer Profile card.
type InsightDimension struct {
	ID         string
	Label      string
	ScorePct   int
	ValueLabel string
}

// InsightsReport aggregates Upstream 1's 8 Zero-PII Bento insight cards cleanly from usage events.
type InsightsReport struct {
	Range             string
	AccountFilter     string
	HasData           bool
	TotalRequests     int64
	TotalTokens       int64
	TotalInputTokens  int64
	TotalCachedTokens int64
	TotalCacheWrite   int64
	TotalOutputTokens int64
	TotalUSD          float64
	CacheSavedUSD     float64
	AvgTokensPerReq   int64

	// 1. Compute Value
	PricedTokenPct   float64
	UnpricedTokens   int64
	ConsumerSharePct float64

	// 2. Cache Hit
	CacheHitRatePct float64

	// 3. Model Mix
	UniqueModels int
	TopModelName string
	TopModelPct  float64
	TopModels    []InsightModelEntry

	// 4. Quota Value
	EffectiveSavingsRatio float64
	ProClaudeSharePct     float64
	FlashSharePct         float64

	// 5. Coding Rhythm
	ActiveDays        int
	LongestStreakDays int
	CurrentStreakDays int
	PeakHour          int
	HasPeakHour       bool
	PeakDay           string
	PeakDayRequests   int64
	ChronotypeTitle   string
	ChronotypeDetail  string
	HourlyRequests    [24]int64
	MorningPct        float64
	DaytimePct        float64
	EveningPct        float64
	LateNightPct      float64

	// 6. Token Velocity
	AvgOutputTPS      float64
	SpeedSampleCount  int64
	MedianTTFT        float64
	P90TTFT           float64
	TotalStreamSec    float64
	TotalTTFTSec      float64
	VelocityByModel   []InsightModelEntry

	// 7. Session Depth
	TotalSessions     int
	AvgReqsPerSession float64
	MaxSessionReqs    int
	ShortSessionPct   float64
	MediumSessionPct  float64
	DeepSessionPct    float64

	// 8. Dev Profile
	ArchetypeTitle     string
	ArchetypeTagline   string
	EstimatedCodeLines int64
	EstimatedDocWords  int64
	DeepEffortPct      float64
	Dimensions         []InsightDimension
}

// LoadInsights computes the 8 Zero-PII Insights Bento cards for rangeKey ("7d"|"30d"|"all") and accountFilter.
func LoadInsights(ctx context.Context, rangeKey string, accountFilter string) InsightsReport {
	hud.LoadPricingOverrides(config.StateDir())
	refreshAccountLookup()
	refreshObservations()

	allEvents := loadMergedEvents(ctx)
	period := 3 // all
	switch strings.ToLower(strings.TrimSpace(rangeKey)) {
	case "7d":
		period = 1
	case "30d":
		period = 2
	default:
		rangeKey = "all"
	}

	filtered := filterEventsByPeriodAndAccount(allEvents, period, accountFilter)
	return buildInsightsFromEvents(filtered, rangeKey, accountFilter)
}

func buildInsightsFromEvents(events []cachedUsageEvent, rangeKey, accountFilter string) InsightsReport {
	out := InsightsReport{
		Range:         rangeKey,
		AccountFilter: accountFilter,
		PeakHour:      -1,
	}
	if len(events) == 0 {
		out.ChronotypeTitle = "暂无样本"
		out.ArchetypeTitle = "等待采集中"
		out.ArchetypeTagline = "完成更多对话与代码生成后解锁画像"
		return out
	}

	out.HasData = true
	now := time.Now()
	loc := now.Location()

	type modelAcc struct {
		model        string
		tokens       int64
		requests     int64
		usd          float64
		speedOut     int64
		speedDur     float64
		speedSamples int64
		ttfts        []float64
	}

	modelsMap := make(map[string]*modelAcc)
	activeDaysSet := make(map[string]int64)
	sessReqCounts := make(map[string]int)
	var pricedTok int64
	var rawNonCachedInputCost float64
	var actualInputCost float64
	var proClaudeTok, flashTok int64
	var deepEffortReqs, knownEffortReqs int64
	var morningReqs, daytimeReqs, eveningReqs, lateNightReqs int64
	var totalSpeedOut, totalSpeedSamples int64
	var totalSpeedDur, totalTTFTSum float64
	ttfts := make([]float64, 0, min(len(events), 4096))

	for _, ev := range events {
		out.TotalRequests++
		out.TotalTokens += ev.TotalTokens
		out.TotalInputTokens += ev.InputTokens
		out.TotalCachedTokens += ev.CachedTokens
		out.TotalCacheWrite += ev.CacheWriteTokens
		out.TotalOutputTokens += ev.OutputTokens
		out.TotalUSD += ev.EstimatedUSD

		if ev.EstimatedUSD > 0 {
			pricedTok += ev.TotalTokens
		} else {
			out.UnpricedTokens += ev.TotalTokens
		}

		// Cache savings & Quota ROI estimation using model pricing if available.
		inR, _, crR, cwR, ok := hud.LookupPrice(ev.Model, float64(ev.Timestamp))
		if ok && inR > 0 {
			noCacheCost := float64(ev.InputTokens+ev.CachedTokens) * inR / 1_000_000.0
			withCacheCost := (float64(ev.InputTokens)*inR + float64(ev.CachedTokens)*crR + float64(ev.CacheWriteTokens)*cwR) / 1_000_000.0
			if noCacheCost > withCacheCost {
				out.CacheSavedUSD += (noCacheCost - withCacheCost)
			}
			rawNonCachedInputCost += noCacheCost
			actualInputCost += withCacheCost
		}

		lowM := strings.ToLower(ev.Model)
		if strings.Contains(lowM, "flash") || strings.Contains(lowM, "hydrogen") || strings.Contains(lowM, "mini") || strings.Contains(lowM, "haiku") {
			flashTok += ev.TotalTokens
		} else {
			proClaudeTok += ev.TotalTokens
		}

		if ev.ThinkingEffort != "" {
			knownEffortReqs++
			if ev.ThinkingEffort == "High" || ev.ThinkingEffort == "Extra High" {
				deepEffortReqs++
			}
		}

		ma := modelsMap[ev.Model]
		if ma == nil {
			ma = &modelAcc{model: ev.Model}
			modelsMap[ev.Model] = ma
		}
		ma.tokens += ev.TotalTokens
		ma.requests++
		ma.usd += ev.EstimatedUSD

		if ev.OutputTokens >= 10 && ev.StreamDur >= 0.1 {
			dur := float64(ev.StreamDur)
			totalSpeedOut += ev.OutputTokens
			totalSpeedDur += dur
			totalSpeedSamples++

			ma.speedOut += ev.OutputTokens
			ma.speedDur += dur
			ma.speedSamples++
		}
		if ev.TTFT > 0 && float64(ev.TTFT) < 600 {
			tVal := float64(ev.TTFT)
			totalTTFTSum += tVal
			if len(ttfts) < 4096 {
				ttfts = append(ttfts, tVal)
			}
			if len(ma.ttfts) < 1024 {
				ma.ttfts = append(ma.ttfts, tVal)
			}
		}

		if ev.Timestamp > 0 {
			tm := time.Unix(ev.Timestamp, 0).In(loc)
			dayKey := tm.Format("2006-01-02")
			activeDaysSet[dayKey]++
			hr := tm.Hour()
			if hr >= 0 && hr < 24 {
				out.HourlyRequests[hr]++
			}
			switch {
			case hr >= 6 && hr < 12:
				morningReqs++
			case hr >= 12 && hr < 18:
				daytimeReqs++
			case hr >= 18 && hr < 23:
				eveningReqs++
			default:
				lateNightReqs++
			}
		}

		sessKey := cleanDBBase(ev.DBFile)
		if sessKey == "" || strings.EqualFold(sessKey, "token_usage_archive.db") {
			if ev.Timestamp > 0 {
				sessKey = "slot:" + fmt.Sprintf("%d", ev.Timestamp/3600)
			} else {
				sessKey = "default"
			}
		}
		sessReqCounts[sessKey]++
	}

	if out.TotalRequests > 0 {
		out.AvgTokensPerReq = out.TotalTokens / out.TotalRequests
		out.MorningPct = round1(float64(morningReqs) * 100 / float64(out.TotalRequests))
		out.DaytimePct = round1(float64(daytimeReqs) * 100 / float64(out.TotalRequests))
		out.EveningPct = round1(float64(eveningReqs) * 100 / float64(out.TotalRequests))
		out.LateNightPct = round1(float64(lateNightReqs) * 100 / float64(out.TotalRequests))
	}
	if out.TotalTokens > 0 {
		out.PricedTokenPct = round1(float64(pricedTok) * 100 / float64(out.TotalTokens))
		out.ProClaudeSharePct = round1(float64(proClaudeTok) * 100 / float64(out.TotalTokens))
		out.FlashSharePct = round1(float64(flashTok) * 100 / float64(out.TotalTokens))
	}
	cacheDenom := out.TotalInputTokens + out.TotalCacheWrite + out.TotalCachedTokens
	if cacheDenom > 0 {
		out.CacheHitRatePct = round1(float64(out.TotalCachedTokens) * 100 / float64(cacheDenom))
	}
	if actualInputCost > 0 && rawNonCachedInputCost >= actualInputCost {
		out.EffectiveSavingsRatio = round1(rawNonCachedInputCost / actualInputCost)
	} else {
		out.EffectiveSavingsRatio = 1.0
	}

	// Build model summaries
	allModels := make([]InsightModelEntry, 0, len(modelsMap))
	for _, ma := range modelsMap {
		spec := hud.ResolveModelCapacity(ma.model)
		share := 0.0
		if out.TotalTokens > 0 {
			share = round1(float64(ma.tokens) * 100 / float64(out.TotalTokens))
		}
		tps := 0.0
		if ma.speedSamples > 0 && ma.speedDur > 0 {
			tps = round1(float64(ma.speedOut) / ma.speedDur)
		}
		medTTFT, _ := percentilesFloat64(ma.ttfts)
		allModels = append(allModels, InsightModelEntry{
			Model:        ma.model,
			DisplayName:  spec.DisplayName,
			ShortName:    spec.ShortLabel,
			Tokens:       ma.tokens,
			SharePct:     share,
			Requests:     ma.requests,
			EstimatedUSD: ma.usd,
			AvgTPS:       tps,
			MedianTTFT:   round2(medTTFT),
			SampleCount:  ma.speedSamples,
		})
	}
	sort.Slice(allModels, func(i, j int) bool {
		return allModels[i].Tokens > allModels[j].Tokens
	})
	out.UniqueModels = len(allModels)
	if len(allModels) > 0 {
		out.TopModelName = allModels[0].DisplayName
		out.TopModelPct = allModels[0].SharePct
	}
	if len(allModels) > 5 {
		out.TopModels = append([]InsightModelEntry(nil), allModels[:5]...)
	} else {
		out.TopModels = allModels
	}

	// Velocity summary
	out.SpeedSampleCount = totalSpeedSamples
	out.TotalStreamSec = round1(totalSpeedDur)
	out.TotalTTFTSec = round1(totalTTFTSum)
	if totalSpeedSamples > 0 && totalSpeedDur > 0 {
		out.AvgOutputTPS = round1(float64(totalSpeedOut) / totalSpeedDur)
	}
	medTTFT, p90TTFT := percentilesFloat64(ttfts)
	out.MedianTTFT = round2(medTTFT)
	out.P90TTFT = round2(p90TTFT)

	velModels := make([]InsightModelEntry, 0, len(allModels))
	for _, m := range allModels {
		if m.SampleCount > 0 {
			velModels = append(velModels, m)
		}
	}
	sort.Slice(velModels, func(i, j int) bool {
		return velModels[i].AvgTPS > velModels[j].AvgTPS
	})
	if len(velModels) > 4 {
		velModels = velModels[:4]
	}
	out.VelocityByModel = velModels

	// Coding Rhythm: streaks, peak day, peak hour, chronotype
	out.ActiveDays = len(activeDaysSet)
	dayKeys := make([]string, 0, len(activeDaysSet))
	for d, cnt := range activeDaysSet {
		dayKeys = append(dayKeys, d)
		if cnt > out.PeakDayRequests {
			out.PeakDayRequests = cnt
			out.PeakDay = d
		}
	}
	sort.Strings(dayKeys)
	out.LongestStreakDays, out.CurrentStreakDays = computeInsightStreaks(dayKeys, now)

	var maxHrVal int64
	for h := 0; h < 24; h++ {
		if out.HourlyRequests[h] > maxHrVal {
			maxHrVal = out.HourlyRequests[h]
			out.PeakHour = h
			out.HasPeakHour = true
		}
	}
	out.ChronotypeTitle, out.ChronotypeDetail = classifyChronotype(out.MorningPct, out.DaytimePct, out.EveningPct, out.LateNightPct, out.HasPeakHour, out.PeakHour)

	// Session depth
	out.TotalSessions = len(sessReqCounts)
	var shortS, medS, deepS int
	for _, cnt := range sessReqCounts {
		if cnt > out.MaxSessionReqs {
			out.MaxSessionReqs = cnt
		}
		switch {
		case cnt <= 5:
			shortS++
		case cnt <= 15:
			medS++
		default:
			deepS++
		}
	}
	if out.TotalSessions > 0 {
		out.AvgReqsPerSession = round1(float64(out.TotalRequests) / float64(out.TotalSessions))
		out.ShortSessionPct = round1(float64(shortS) * 100 / float64(out.TotalSessions))
		out.MediumSessionPct = round1(float64(medS) * 100 / float64(out.TotalSessions))
		out.DeepSessionPct = round1(float64(deepS) * 100 / float64(out.TotalSessions))
	}

	// Dev Profile
	if knownEffortReqs > 0 {
		out.DeepEffortPct = round1(float64(deepEffortReqs) * 100 / float64(knownEffortReqs))
	}
	out.EstimatedCodeLines = out.TotalOutputTokens / 16
	out.EstimatedDocWords = out.TotalOutputTokens * 3 / 4

	cacheScore := int(math.Min(100, math.Round(out.CacheHitRatePct*1.05)))
	deepThinkScore := int(math.Min(100, math.Round(out.DeepEffortPct)))
	if knownEffortReqs == 0 {
		deepThinkScore = int(math.Min(100, math.Round(out.ProClaudeSharePct*0.9)))
	}
	sessionDepthScore := int(math.Min(100, math.Round(out.DeepSessionPct*1.8+out.AvgReqsPerSession*3.0)))
	modelAgilityScore := int(math.Min(100, float64(out.UniqueModels)*22.0))
	covered := max(7, out.ActiveDays)
	if rangeKey == "30d" {
		covered = max(30, out.ActiveDays)
	}
	cadenceScore := int(math.Min(100, math.Round(float64(out.ActiveDays)*100.0/float64(covered))))

	out.Dimensions = []InsightDimension{
		{ID: "cache", Label: "缓存利用", ScorePct: cacheScore, ValueLabel: fmt.Sprintf("%.1f%%", out.CacheHitRatePct)},
		{ID: "deep_thinking", Label: "深度推理", ScorePct: deepThinkScore, ValueLabel: fmt.Sprintf("%d 分", deepThinkScore)},
		{ID: "session_depth", Label: "会话深度", ScorePct: sessionDepthScore, ValueLabel: fmt.Sprintf("%.1f 步/会话", out.AvgReqsPerSession)},
		{ID: "model_agility", Label: "模型协同", ScorePct: modelAgilityScore, ValueLabel: fmt.Sprintf("%d 个模型", out.UniqueModels)},
		{ID: "cadence", Label: "节奏稳定", ScorePct: cadenceScore, ValueLabel: fmt.Sprintf("%d 天活跃", out.ActiveDays)},
	}
	out.ArchetypeTitle, out.ArchetypeTagline = classifyDevArchetype(out)
	return out
}

func computeInsightStreaks(sortedDays []string, now time.Time) (longest, current int) {
	if len(sortedDays) == 0 {
		return 0, 0
	}
	daySet := make(map[string]bool, len(sortedDays))
	var prev time.Time
	curRun := 0
	for i, d := range sortedDays {
		daySet[d] = true
		parsed, err := time.ParseInLocation("2006-01-02", d, now.Location())
		if err != nil {
			continue
		}
		if i == 0 {
			curRun = 1
		} else {
			diff := int(math.Round(parsed.Sub(prev).Hours() / 24.0))
			if diff == 1 {
				curRun++
			} else {
				curRun = 1
			}
		}
		if curRun > longest {
			longest = curRun
		}
		prev = parsed
	}
	anchor := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if !daySet[anchor.Format("2006-01-02")] {
		anchor = anchor.AddDate(0, 0, -1)
	}
	for daySet[anchor.Format("2006-01-02")] {
		current++
		anchor = anchor.AddDate(0, 0, -1)
	}
	return longest, current
}

func classifyChronotype(morning, daytime, evening, lateNight float64, hasPeak bool, peakHour int) (string, string) {
	peakStr := "日常时段"
	if hasPeak {
		peakStr = fmt.Sprintf("%02d:00-%02d:00", peakHour, (peakHour+1)%24)
	}
	switch {
	case lateNight >= 28:
		return "深夜构建者", fmt.Sprintf("深夜占比 %.0f%%，峰值常出现在 %s", lateNight, peakStr)
	case morning >= 35:
		return "晨间效率派", fmt.Sprintf("清晨时段活跃 %.0f%%，灵感高峰 %s", morning, peakStr)
	case evening >= 35:
		return "晚间冲刺者", fmt.Sprintf("傍晚与夜间占比 %.0f%%，高频时段 %s", evening+lateNight, peakStr)
	default:
		return "稳定日间派", fmt.Sprintf("日间主力输出 %.0f%%，稳定高峰在 %s", daytime, peakStr)
	}
}

func classifyDevArchetype(r InsightsReport) (string, string) {
	if r.TotalRequests < 15 {
		return "样本校准中", fmt.Sprintf("当前 %d 次调用，累积更多请求后生成精准画像", r.TotalRequests)
	}
	switch {
	case r.DeepEffortPct >= 35 || (r.ProClaudeSharePct >= 75 && r.AvgReqsPerSession >= 8):
		return "深度架构师", "偏好高推理能力模型与长链路问题拆解，注重复杂工程一次成型"
	case r.FlashSharePct >= 55 && r.AvgOutputTPS >= 90:
		return "极速迭代工匠", "善用轻量高速模型维持高吞吐节奏，快速试错并持续交付"
	case r.CacheHitRatePct >= 85 && r.UniqueModels >= 3:
		return "多模型调度官", "在高缓存复用率下灵活切换多模型协同，兼顾成本与输出质量"
	default:
		return "均衡全栈探索者", "在深度思考与快速执行之间保持稳健平衡，覆盖多样化开发场景"
	}
}

func percentilesFloat64(vals []float64) (p50, p90 float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	p50 = cp[(len(cp)-1)*50/100]
	p90 = cp[(len(cp)-1)*90/100]
	return p50, p90
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
