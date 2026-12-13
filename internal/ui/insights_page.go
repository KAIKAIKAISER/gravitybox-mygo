package ui

import (
	"fmt"

	mygoui "github.com/egoist/mygo/ui"

	"gravitybox-mygo/internal/usage"
)

func (a *App) insightsPage(c *mygoui.Context) {
	t := c.Theme()
	rep := a.insightsReport

	acctOptions := []string{"全部账号"}
	for _, acc := range a.savedAccounts {
		acctOptions = append(acctOptions, acc.Email)
	}
	if a.liveQuota.Connected && a.liveQuota.Email != "" {
		found := false
		for _, o := range acctOptions {
			if o == a.liveQuota.Email {
				found = true
				break
			}
		}
		if !found {
			acctOptions = append(acctOptions, a.liveQuota.Email)
		}
	}

	mygoui.Column(c).Gap(10).Children(func() {
		mygoui.Row(c).Gap(8).AlignItems(mygoui.Center).Children(func() {
			mygoui.Text(c, a.t("nav.insights", "洞察")).FontSize(22).Bold().Grow(1)
			if mygoui.Button(c, "刷新").Clicked() {
				a.refreshAsync()
			}
		})
		mygoui.Row(c).Gap(8).AlignItems(mygoui.Center).Children(func() {
			if mygoui.Segmented(c, &a.insightsRangeIdx, "近 7 天", "近 30 天", "全部").Label("时间窗口").Changed() {
				a.refreshAsync()
			}
			if mygoui.Select(c, &a.usageAcctFilter, acctOptions).Label("账号筛选").Changed() {
				a.refreshAsync()
			}
			mygoui.Spacer(c)
			mygoui.Badge(c, fmt.Sprintf("%d 天活跃 · %d 次请求", rep.ActiveDays, rep.TotalRequests))
		})
		mygoui.Text(c, "Zero-PII 本地深度洞察：自动合并 Antigravity 桌面端与 agy CLI 数据源，仅统计用量行为与效率维度。").
			FontSize(11).TextColor(t.TextMuted)
	})

	if !rep.HasData {
		a.card(c, "", func() {
			mygoui.Column(c).Padding(24, 0).Center().Gap(6).Children(func() {
				mygoui.Text(c, "当前时间窗口暂无足够的本地使用记录").FontSize(14).Bold()
				mygoui.Text(c, "使用 Antigravity 或 agy CLI 完成几轮对话后，将自动生成 8 维开发者洞察卡片。").
					FontSize(12).TextColor(t.TextMuted)
			})
		})
		return
	}

	// Row 1: 算力价值 + 缓存效率
	mygoui.Grid(c).Columns(2).Gap(12).Children(func() {
		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "算力价值").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, fmt.Sprintf("定价覆盖 %.0f%%", rep.PricedTokenPct))
			})
			mygoui.Text(c, usage.FormatUSD(rep.TotalUSD)).FontSize(28).Bold()
			mygoui.Text(c, fmt.Sprintf("总消耗 %s Token · 均值 %s/req",
				usage.FormatTokens(rep.TotalTokens), usage.FormatTokens(rep.AvgTokensPerReq))).
				FontSize(12).TextColor(t.TextMuted)
			mygoui.Divider(c)
			a.kvRow(c, "输出总量", usage.FormatTokens(rep.TotalOutputTokens))
			a.kvRow(c, "估算产出代码", fmt.Sprintf("约 %d 行", rep.EstimatedCodeLines))
		})

		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "缓存效率").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, fmt.Sprintf("节省 %s", usage.FormatUSD(rep.CacheSavedUSD)))
			})
			mygoui.Text(c, fmt.Sprintf("%.1f%%", rep.CacheHitRatePct)).FontSize(28).Bold()
			mygoui.Text(c, fmt.Sprintf("缓存读取 %s · 新增输入 %s",
				usage.FormatTokens(rep.TotalCachedTokens), usage.FormatTokens(rep.TotalInputTokens))).
				FontSize(12).TextColor(t.TextMuted)
			mygoui.Meter(c, rep.CacheHitRatePct, 0, 100, &mygoui.MeterLevels{
				NormalColor: mygoui.RGB(22, 163, 74),
			}).Label("缓存命中率")
		})
	})

	// Row 2: 模型构成 + 配额效益
	mygoui.Grid(c).Columns(2).Gap(12).Children(func() {
		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "模型构成").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, fmt.Sprintf("%d 个活跃模型", rep.UniqueModels))
			})
			if rep.TopModelName != "" {
				mygoui.Text(c, fmt.Sprintf("主力模型：%s (%.1f%%)", rep.TopModelName, rep.TopModelPct)).
					FontSize(13).Bold()
			}
			for _, m := range rep.TopModels {
				mygoui.Column(c.Key("imix-"+m.Model)).Gap(3).Children(func() {
					mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
						mygoui.Text(c, m.DisplayName).FontSize(12).Grow(1).NoWrap()
						mygoui.Text(c, fmt.Sprintf("%.1f%% · %s", m.SharePct, usage.FormatTokens(m.Tokens))).
							FontSize(11).TextColor(t.TextMuted).NoWrap()
					})
					mygoui.Meter(c, m.SharePct, 0, 100, nil).Label(m.DisplayName)
				})
			}
		})

		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "配额效益").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, fmt.Sprintf("%.1fx 缓存增效", rep.EffectiveSavingsRatio))
			})
			mygoui.Text(c, fmt.Sprintf("高推理 / Pro 家族占比 %.1f%%", rep.ProClaudeSharePct)).
				FontSize(20).Bold()
			mygoui.Text(c, fmt.Sprintf("高速轻量 (Flash/Hydrogen) 占比 %.1f%%", rep.FlashSharePct)).
				FontSize(12).TextColor(t.TextMuted)
			mygoui.Meter(c, rep.ProClaudeSharePct, 0, 100, &mygoui.MeterLevels{
				NormalColor: mygoui.RGB(124, 58, 237),
			}).Label("主力高算力比例")
			mygoui.Divider(c)
			a.kvRow(c, "高思考档位使用率", fmt.Sprintf("%.1f%%", rep.DeepEffortPct))
			a.kvRow(c, "未定价 Token", usage.FormatTokens(rep.UnpricedTokens))
		})
	})

	// Row 3: 生成速率 + 会话深度
	mygoui.Grid(c).Columns(2).Gap(12).Children(func() {
		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "生成速率").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, fmt.Sprintf("%d 样本", rep.SpeedSampleCount))
			})
			tpsTxt := "—"
			if rep.SpeedSampleCount > 0 {
				tpsTxt = fmt.Sprintf("%.1f tok/s", rep.AvgOutputTPS)
			}
			mygoui.Text(c, tpsTxt).FontSize(26).Bold()
			mygoui.Text(c, fmt.Sprintf("TTFT 中位 %.2fs · P90 %.2fs · 累计流式 %.1fs",
				rep.MedianTTFT, rep.P90TTFT, rep.TotalStreamSec)).FontSize(12).TextColor(t.TextMuted)
			for _, vm := range rep.VelocityByModel {
				a.kvRow(c, vm.DisplayName, fmt.Sprintf("%.1f tok/s (%.2fs TTFT)", vm.AvgTPS, vm.MedianTTFT))
			}
		})

		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "会话深度").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, fmt.Sprintf("%d 个会话", rep.TotalSessions))
			})
			mygoui.Text(c, fmt.Sprintf("平均 %.1f 步 / 会话", rep.AvgReqsPerSession)).FontSize(26).Bold()
			mygoui.Text(c, fmt.Sprintf("最深单会话 %d 步 · 深度会话占比 %.1f%%",
				rep.MaxSessionReqs, rep.DeepSessionPct)).FontSize(12).TextColor(t.TextMuted)
			mygoui.Divider(c)
			a.kvRow(c, "短平快 (1-5 步)", fmt.Sprintf("%.1f%%", rep.ShortSessionPct))
			a.kvRow(c, "常规迭代 (6-15 步)", fmt.Sprintf("%.1f%%", rep.MediumSessionPct))
			a.kvRow(c, "深度攻坚 (16+ 步)", fmt.Sprintf("%.1f%%", rep.DeepSessionPct))
		})
	})

	// Row 4: 编码节律 + 开发者画像
	mygoui.Grid(c).Columns(2).Gap(12).Children(func() {
		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "编码节律").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, rep.ChronotypeTitle)
			})
			mygoui.Text(c, rep.ChronotypeDetail).FontSize(12).TextColor(t.TextMuted)
			mygoui.Row(c).Gap(16).Children(func() {
				mygoui.Text(c, fmt.Sprintf("最长连续 %d 天", rep.LongestStreakDays)).FontSize(13).Bold()
				mygoui.Text(c, fmt.Sprintf("当前连击 %d 天", rep.CurrentStreakDays)).FontSize(13).Bold()
				if rep.PeakDay != "" {
					mygoui.Text(c, fmt.Sprintf("峰值日 %s (%d 次)", rep.PeakDay, rep.PeakDayRequests)).FontSize(12).TextColor(t.TextMuted)
				}
			})
			buckets := make([]usage.ChartBucket, 24)
			for h := 0; h < 24; h++ {
				buckets[h] = usage.ChartBucket{Label: fmt.Sprintf("%02d时", h), Tokens: rep.HourlyRequests[h]}
			}
			a.barChart(c, buckets, 120)
			mygoui.Text(c, fmt.Sprintf("早 %.0f%% · 昼 %.0f%% · 晚 %.0f%% · 深夜 %.0f%%",
				rep.MorningPct, rep.DaytimePct, rep.EveningPct, rep.LateNightPct)).FontSize(11).TextColor(t.TextMuted)
		})

		a.card(c, "", func() {
			mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
				mygoui.Text(c, "开发者画像").FontSize(15).Bold().Grow(1)
				mygoui.Badge(c, rep.ArchetypeTitle)
			})
			mygoui.Text(c, rep.ArchetypeTagline).FontSize(12).TextColor(t.TextMuted)
			mygoui.Divider(c)
			for _, dim := range rep.Dimensions {
				mygoui.Column(c.Key("idim-"+dim.ID)).Gap(2).Children(func() {
					mygoui.Row(c).AlignItems(mygoui.Center).Children(func() {
						mygoui.Text(c, dim.Label).FontSize(12).Bold().Grow(1)
						mygoui.Text(c, dim.ValueLabel).FontSize(11).TextColor(t.TextMuted)
					})
					mygoui.Meter(c, float64(dim.ScorePct), 0, 100, nil).Label(dim.Label)
				})
			}
		})
	})
}
