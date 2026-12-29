package backend

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"teda/internal/feedback"
	"teda/internal/uiprotocol"
)

const (
	l4FeedbackSourceOK          = "ok"
	l4FeedbackSourceEmpty       = "empty"
	l4FeedbackSourceUnavailable = "unavailable"

	l4FeedbackPageLimit     = 1000
	l4FeedbackMaxPages      = 200
	l4FeedbackMaxChainDepth = 32
)

var l4ScoredLayers = []string{"L2", "L3", "L4"}

// collectL4FeedbackMetrics 从本机真实反馈回执聚合 L2–L4 的困惑度与自解决率/上送解决率。
// 反馈库未启用、未授权、未就绪或无记录时绝不报错阻塞 ui.l4.overview，也不以 0 冒充缺测。
func (s *Service) collectL4FeedbackMetrics(ctx context.Context, wsIdentity uiprotocol.WorkspaceIdentityOut) *uiprotocol.L4FeedbackMetricsOut {
	if s.tasks == nil {
		return unavailableL4Feedback("当前后台缺少任务工程登记，无法核对反馈回执来源。")
	}
	projects := make([]*TaskWorkspace, 0, len(s.tasks.workspaces))
	seenRef := map[string]bool{}
	for _, project := range s.tasks.workspaces {
		if project == nil || seenRef[project.Ref] {
			continue
		}
		seenRef[project.Ref] = true
		projects = append(projects, project)
	}
	slices.SortFunc(projects, func(a, b *TaskWorkspace) int { return strings.Compare(a.Ref, b.Ref) })
	if len(projects) == 0 {
		return unavailableL4Feedback("当前工作空间未登记可读取反馈的受信工程路径，暂不展示困惑度与解决率。")
	}

	var allReceipts []feedback.Receipt
	singleBinding := ""
	readyCount, notReadyCount, disabledCount, deniedCount, otherErrCount := 0, 0, 0, 0, 0
	for _, project := range projects {
		receipts, binding, err := s.readL4FeedbackProjectReceipts(ctx, project)
		switch {
		case err == nil:
			readyCount++
			allReceipts = append(allReceipts, receipts...)
			if readyCount == 1 {
				singleBinding = binding
			}
		case errors.Is(err, feedback.ErrNotReady):
			notReadyCount++
		case errors.Is(err, feedback.ErrDisabled):
			disabledCount++
		case errors.Is(err, feedback.ErrDenied):
			deniedCount++
		default:
			otherErrCount++
		}
	}

	if readyCount == 0 {
		switch {
		case notReadyCount > 0 && disabledCount == 0 && deniedCount == 0 && otherErrCount == 0:
			out := computeL4FeedbackMetrics(nil)
			out.SourceStatus = l4FeedbackSourceEmpty
			out.Note = "反馈库尚未建立，当前暂无分层承接与困惑度记录（无样本不填零）。"
			return out
		case disabledCount > 0 && notReadyCount == 0 && deniedCount == 0 && otherErrCount == 0:
			return unavailableL4Feedback("本机反馈采集未启用，当前没有可读取的反馈回执来源。")
		case deniedCount > 0 && notReadyCount == 0 && disabledCount == 0 && otherErrCount == 0:
			return unavailableL4Feedback("当前未获反馈回执读取授权，暂不展示困惑度与自解决率。")
		default:
			return unavailableL4Feedback("反馈回执来源暂不可完整读取（未就绪、未授权或授权状态已变化），本次不生成指标。")
		}
	}

	out := computeL4FeedbackMetrics(allReceipts)
	if readyCount == 1 {
		out.SourceBinding = singleBinding
	}
	if out.Handlings == 0 {
		out.SourceStatus = l4FeedbackSourceEmpty
		out.Note = "反馈库中暂无 L2–L4 层有效承接记录，困惑度与解决率均为无样本（不填零）。"
	} else {
		out.SourceStatus = l4FeedbackSourceOK
		out.Note = "每笔承接取各决策点首次有效评分的峰值；日均困惑度仅除以有分承接数，未评分承接仍计入自解决率分母（按 UTC 自然日归账）。"
	}
	if readyCount < len(projects) {
		out.Note += " 部分工程反馈源未就绪或未获授权，未纳入本次汇总。"
	}
	return out
}

func unavailableL4Feedback(note string) *uiprotocol.L4FeedbackMetricsOut {
	out := computeL4FeedbackMetrics(nil)
	out.SourceStatus = l4FeedbackSourceUnavailable
	out.Note = note
	return out
}

func (s *Service) readL4FeedbackProjectReceipts(ctx context.Context, project *TaskWorkspace) ([]feedback.Receipt, string, error) {
	host, prob := s.collabMeetFeedbackHost(project)
	if prob != nil {
		return nil, "", errors.New("l4 feedback host identity unavailable")
	}
	var (
		out     []feedback.Receipt
		binding string
		after   uint64
		through *uint64
	)
	for pageIdx := 0; pageIdx < l4FeedbackMaxPages; pageIdx++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		page, err := feedback.PageHostWindow(ctx, host, binding, after, through, l4FeedbackPageLimit)
		if err != nil {
			return nil, "", err
		}
		binding = page.Binding
		out = append(out, page.Receipts...)
		after = page.NextSeq
		throughSeq := page.ThroughSeq
		through = &throughSeq
		if !page.HasMore {
			return out, binding, nil
		}
	}
	return nil, "", feedback.ErrWindow
}

type l4HandlingRecord struct {
	h             feedback.Handling
	acceptedAt    time.Time
	outcome       string
	transferredTo string
}

type l4DecisionEntry struct {
	pointID string
	order   int
	seq     int64
	score   *float64
}

type l4BucketAcc struct {
	handlings           int
	selfResolved        int
	escalated           int
	directResolved      int
	finalResolved       int
	confusionValid      int
	confusionApplicable int
	confusionSum        float64
}

func (a *l4BucketAcc) snapshot(layer string) uiprotocol.L4FeedbackBucketOut {
	return uiprotocol.L4FeedbackBucketOut{
		Layer:                layer,
		Handlings:            a.handlings,
		SelfResolved:         a.selfResolved,
		SelfResolutionRate:   l4RatePercent(a.selfResolved, a.handlings),
		Escalated:            a.escalated,
		DirectResolved:       a.directResolved,
		DirectResolutionRate: l4RatePercent(a.directResolved, a.escalated),
		FinalResolved:        a.finalResolved,
		FinalResolutionRate:  l4RatePercent(a.finalResolved, a.escalated),
		ConfusionMean:        l4Mean(a.confusionSum, a.confusionValid),
		ConfusionValid:       a.confusionValid,
		ConfusionApplicable:  a.confusionApplicable,
	}
}

func l4RatePercent(num, den int) *float64 {
	if den <= 0 {
		return nil
	}
	v := float64(num) * 100 / float64(den)
	return &v
}

func l4Mean(sum float64, count int) *float64 {
	if count <= 0 {
		return nil
	}
	v := sum / float64(count)
	return &v
}

func l4ScoredLayer(layer string) bool {
	return layer == "L2" || layer == "L3" || layer == "L4"
}

func l4ResolvedOutcome(outcome string) bool {
	return outcome == "direct" || outcome == "assisted"
}

func l4ValidScore(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 100
}

// computeL4FeedbackMetrics 按反馈口径纯函数聚合回执：首评峰值、分母独立、重复回执去重。
func computeL4FeedbackMetrics(receipts []feedback.Receipt) *uiprotocol.L4FeedbackMetricsOut {
	ordered := slices.Clone(receipts)
	slices.SortStableFunc(ordered, func(a, b feedback.Receipt) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		return 0
	})

	handlings := map[string]*l4HandlingRecord{}
	transfersByFrom := map[string]string{}
	dispositions := map[string]string{}
	decisionsByHandling := map[string][]l4DecisionEntry{}
	seenEvents := map[string]bool{}
	type ratingKey struct {
		handlingID, pointID string
		order               int
	}
	seenRatingOrder := map[ratingKey]bool{}

	for _, r := range ordered {
		f := r.Fact
		if f.EventID != "" {
			if seenEvents[f.EventID] {
				continue
			}
			seenEvents[f.EventID] = true
		}
		switch {
		case f.Handling != nil:
			h := *f.Handling
			if _, exists := handlings[h.ID]; !exists {
				handlings[h.ID] = &l4HandlingRecord{h: h, acceptedAt: f.At}
			}
		case f.Transfer != nil:
			if _, exists := transfersByFrom[f.Transfer.FromID]; !exists {
				transfersByFrom[f.Transfer.FromID] = f.Transfer.Receiver.ID
			}
			h := f.Transfer.Receiver
			if _, exists := handlings[h.ID]; !exists {
				handlings[h.ID] = &l4HandlingRecord{h: h, acceptedAt: f.At}
			}
		case f.Decision != nil:
			d := f.Decision
			key := ratingKey{handlingID: d.HandlingID, pointID: d.PointID, order: d.Order}
			if seenRatingOrder[key] {
				continue
			}
			seenRatingOrder[key] = true
			decisionsByHandling[d.HandlingID] = append(decisionsByHandling[d.HandlingID], l4DecisionEntry{
				pointID: d.PointID, order: d.Order, seq: r.Sequence, score: d.Score,
			})
		case f.Disposition != nil:
			if _, exists := dispositions[f.Disposition.HandlingID]; !exists {
				dispositions[f.Disposition.HandlingID] = f.Disposition.Outcome
			}
		}
	}

	for id, rec := range handlings {
		if to, ok := transfersByFrom[id]; ok {
			rec.transferredTo = to
		} else {
			rec.outcome = dispositions[id]
		}
	}

	ids := make([]string, 0, len(handlings))
	for id := range handlings {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	overall := &l4BucketAcc{}
	byLayerAcc := map[string]*l4BucketAcc{}
	dayOverall := map[string]*l4BucketAcc{}
	dayLayer := map[string]map[string]*l4BucketAcc{}
	for _, layer := range l4ScoredLayers {
		byLayerAcc[layer] = &l4BucketAcc{}
	}

	for _, id := range ids {
		rec := handlings[id]
		layer := rec.h.Layer
		if !l4ScoredLayer(layer) || rec.h.UserDecision {
			continue
		}
		day := rec.acceptedAt.UTC().Format(time.DateOnly)
		if dayOverall[day] == nil {
			dayOverall[day] = &l4BucketAcc{}
			dayLayer[day] = map[string]*l4BucketAcc{}
			for _, l := range l4ScoredLayers {
				dayLayer[day][l] = &l4BucketAcc{}
			}
		}

		peak := l4HandlingPeak(decisionsByHandling[id])
		targets := []*l4BucketAcc{overall, byLayerAcc[layer], dayOverall[day], dayLayer[day][layer]}
		for _, acc := range targets {
			acc.handlings++
			if l4ResolvedOutcome(rec.outcome) {
				acc.selfResolved++
			}
			acc.confusionApplicable++
			if peak != nil {
				acc.confusionValid++
				acc.confusionSum += *peak
			}
		}

		if rec.transferredTo != "" {
			receiverOutcome := ""
			if receiver, ok := handlings[rec.transferredTo]; ok {
				receiverOutcome = receiver.outcome
			}
			direct := l4ResolvedOutcome(receiverOutcome)
			final := l4ChainResolved(rec.transferredTo, handlings)
			for _, acc := range targets {
				acc.escalated++
				if direct {
					acc.directResolved++
				}
				if final {
					acc.finalResolved++
				}
			}
		}
	}

	byLayer := make(map[string]uiprotocol.L4FeedbackBucketOut, len(l4ScoredLayers))
	for _, layer := range l4ScoredLayers {
		byLayer[layer] = byLayerAcc[layer].snapshot(layer)
	}

	dates := make([]string, 0, len(dayOverall))
	for day := range dayOverall {
		dates = append(dates, day)
	}
	slices.Sort(dates)
	daily := make([]uiprotocol.L4FeedbackDailyOut, 0, len(dates))
	for _, day := range dates {
		acc := dayOverall[day]
		dayLayers := make(map[string]uiprotocol.L4FeedbackBucketOut, len(l4ScoredLayers))
		for _, layer := range l4ScoredLayers {
			dayLayers[layer] = dayLayer[day][layer].snapshot(layer)
		}
		daily = append(daily, uiprotocol.L4FeedbackDailyOut{
			Date:                day,
			Handlings:           acc.handlings,
			SelfResolved:        acc.selfResolved,
			SelfResolutionRate:  l4RatePercent(acc.selfResolved, acc.handlings),
			ConfusionMean:       l4Mean(acc.confusionSum, acc.confusionValid),
			ConfusionValid:      acc.confusionValid,
			ConfusionApplicable: acc.confusionApplicable,
			ByLayer:             dayLayers,
		})
	}

	summary := overall.snapshot("")
	return &uiprotocol.L4FeedbackMetricsOut{
		SourceStatus:         l4FeedbackSourceOK,
		Handlings:            summary.Handlings,
		SelfResolved:         summary.SelfResolved,
		SelfResolutionRate:   summary.SelfResolutionRate,
		Escalated:            summary.Escalated,
		DirectResolved:       summary.DirectResolved,
		DirectResolutionRate: summary.DirectResolutionRate,
		FinalResolved:        summary.FinalResolved,
		FinalResolutionRate:  summary.FinalResolutionRate,
		ConfusionMean:        summary.ConfusionMean,
		ConfusionValid:       summary.ConfusionValid,
		ConfusionApplicable:  summary.ConfusionApplicable,
		ByLayer:              byLayer,
		Daily:                daily,
	}
}

// l4HandlingPeak 每个决策点只取按 Order 排序后的首次有效评分（0–100），再取这些首评分的最高值。
func l4HandlingPeak(entries []l4DecisionEntry) *float64 {
	byPoint := map[string][]l4DecisionEntry{}
	for _, e := range entries {
		byPoint[e.pointID] = append(byPoint[e.pointID], e)
	}
	var peak *float64
	for _, pointEntries := range byPoint {
		slices.SortStableFunc(pointEntries, func(a, b l4DecisionEntry) int {
			if a.order != b.order {
				return a.order - b.order
			}
			return int(a.seq - b.seq)
		})
		for _, e := range pointEntries {
			if e.score == nil || !l4ValidScore(*e.score) {
				continue
			}
			if peak == nil || *e.score > *peak {
				v := *e.score
				peak = &v
			}
			break
		}
	}
	return peak
}

func l4ChainResolved(receiverID string, handlings map[string]*l4HandlingRecord) bool {
	cur := receiverID
	seen := map[string]bool{}
	for depth := 0; depth < l4FeedbackMaxChainDepth; depth++ {
		if seen[cur] {
			return false
		}
		seen[cur] = true
		rec, ok := handlings[cur]
		if !ok {
			return false
		}
		if rec.transferredTo == "" {
			return l4ResolvedOutcome(rec.outcome)
		}
		cur = rec.transferredTo
	}
	return false
}
