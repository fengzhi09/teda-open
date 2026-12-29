package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// boardFake 通过真实 JSON 协议模拟看板后台，验证 B02 T04–T06 与 T08 的全部 TUI 交互。
type boardFake struct {
	topics         []uiprotocol.BoardTopic
	goals          []uiprotocol.BoardGoal
	suites         []uiprotocol.BoardSuiteInfo
	applyCalls     []map[string]any
	seenCmdIDs     map[string]bool
	secretsSeen    []string
	nextTopicSeq   int
	nextGoalSeq    int
	nextQSeq       int
	nextDlvSeq     int
	csBudgetAnswer map[string]string
	onSecretAnswer func(g *uiprotocol.BoardGoal, args map[string]any) *uiprotocol.Problem
}

func newBoardFake() *boardFake {
	now := time.Now().UTC()
	return &boardFake{
		suites: []uiprotocol.BoardSuiteInfo{
			{
				SuiteID:       uiprotocol.SuiteCodingID,
				SuiteRevision: uiprotocol.SuiteCodingRevision,
				Name:          "预置编码套件",
				Mode:          "DAG",
				Summary:       "按有向无环图组织编码执行与独立验收，选用后不自动执行。",
				StatusLabel:   "实验样品",
				ArtifactType:  "reviewable_patch@1",
				Effects:       []string{"read_granted_sources", "edit_isolated_copy", "test_isolated_copy"},
			},
			{
				SuiteID:       uiprotocol.SuiteCustomerServiceID,
				SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
				Name:          "女装售前客服套件",
				Mode:          "Markdown",
				Summary:       "按总纲与分篇生成售前回复草稿、选款依据与待核实项，不发送不建单。",
				StatusLabel:   "实验样品",
				ArtifactType:  "recommendation_draft@1",
				Effects:       []string{"read_granted_sources", "draft_for_review"},
			},
		},
		topics: []uiprotocol.BoardTopic{
			{ID: "top-1", Revision: 1, Title: "0.5 双场景试用", Summary: "编码与客服目标", GoalCount: 2, UpdatedAt: now},
		},
		goals: []uiprotocol.BoardGoal{
			{
				ID:           "goal-1",
				TopicID:      "top-1",
				Revision:     1,
				SpecRevision: 1,
				Title:        "商品卡低库存提示",
				Objective:    "库存 1-4 显示 low，5-9 显示 ok",
				Status:       "active",
				StatusLabel:  "进行中",
				Suite: &uiprotocol.BoardSuiteBinding{
					SuiteID:       uiprotocol.SuiteCodingID,
					SuiteRevision: uiprotocol.SuiteCodingRevision,
					Name:          "预置编码套件",
					Mode:          "DAG",
				},
				UpdatedAt: now,
			},
			{
				ID:           "goal-2",
				TopicID:      "top-1",
				Revision:     1,
				SpecRevision: 1,
				Title:        "女装连衣裙售前咨询",
				Objective:    "顾客想买通勤连衣裙，尚未告知预算",
				Status:       "active",
				StatusLabel:  "进行中",
				UpdatedAt:    now,
			},
		},
		seenCmdIDs:     map[string]bool{},
		csBudgetAnswer: map[string]string{},
		nextTopicSeq:   1,
		nextGoalSeq:    2,
	}
}

func (f *boardFake) out(base uiprotocol.Base, includeClosed bool, rec *uiprotocol.BoardReceipt) uiprotocol.BoardOut {
	goals := make([]uiprotocol.BoardGoal, 0, len(f.goals))
	var sum uiprotocol.BoardSummary
	sum.TopicCount = len(f.topics)
	for _, g := range f.goals {
		if !includeClosed && (g.Status == "canceled" || g.Status == "completed") {
			continue
		}
		sum.GoalCount++
		if g.Status == "active" {
			sum.ActiveGoalCount++
		}
		if g.PendingQuestion != nil {
			sum.PendingQuestionCount++
		}
		sum.DeliveryCount += len(g.Deliveries)
		goals = append(goals, g)
	}
	return uiprotocol.BoardOut{
		Base:           base,
		WorkspaceLabel: "demo-ws",
		Summary:        sum,
		Topics:         append([]uiprotocol.BoardTopic(nil), f.topics...),
		Goals:          goals,
		Suites:         append([]uiprotocol.BoardSuiteInfo(nil), f.suites...),
		Receipt:        rec,
	}
}

func (f *boardFake) goalIndex(id string) int {
	for i := range f.goals {
		if f.goals[i].ID == id {
			return i
		}
	}
	return -1
}

func (f *boardFake) topicIndex(id string) int {
	for i := range f.topics {
		if f.topics[i].ID == id {
			return i
		}
	}
	return -1
}

func (f *boardFake) routes(cf *chatFake) map[string]route {
	r := chatRoutes(cf)
	r[uiprotocol.FuncBoardGet] = func(args map[string]any, base uiprotocol.Base) any {
		inc, _ := args["include_closed"].(bool)
		return f.out(base, inc, nil)
	}
	r[uiprotocol.FuncBoardApply] = func(args map[string]any, base uiprotocol.Base) any {
		f.applyCalls = append(f.applyCalls, args)
		cmdID := asString(args["command_id"])
		action := asString(args["action"])
		now := time.Now().UTC()
		replayed := f.seenCmdIDs[cmdID]
		f.seenCmdIDs[cmdID] = true
		if replayed {
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, Replayed: true, Summary: "幂等重放"})
		}

		switch action {
		case uiprotocol.BoardActionCreateTopic:
			f.nextTopicSeq++
			id := fmt.Sprintf("top-%d", f.nextTopicSeq)
			f.topics = append(f.topics, uiprotocol.BoardTopic{
				ID: id, Revision: 1, Title: asString(args["title"]), Summary: asString(args["summary"]), UpdatedAt: now,
			})
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: id, ResultID: id, Revision: 1, Summary: "已新建议题"})

		case uiprotocol.BoardActionUpdateTopic:
			idx := f.topicIndex(asString(args["topic_id"]))
			if idx < 0 {
				return &uiprotocol.Problem{Code: uiprotocol.CodeNotFound, Message: "议题不存在。"}
			}
			f.topics[idx].Revision++
			if v := asString(args["title"]); v != "" {
				f.topics[idx].Title = v
			}
			if v := asString(args["summary"]); v != "" {
				f.topics[idx].Summary = v
			}
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: f.topics[idx].ID, Revision: f.topics[idx].Revision, Summary: "已更新议题"})

		case uiprotocol.BoardActionCreateGoal:
			f.nextGoalSeq++
			id := fmt.Sprintf("goal-%d", f.nextGoalSeq)
			tid := asString(args["topic_id"])
			g := uiprotocol.BoardGoal{
				ID: id, TopicID: tid, Revision: 1, SpecRevision: 1,
				Title: asString(args["title"]), Objective: asString(args["objective"]),
				Status: "active", StatusLabel: "进行中", UpdatedAt: now,
			}
			if note := asString(args["note"]); note != "" {
				g.Notes = []string{note}
			}
			f.goals = append(f.goals, g)
			if ti := f.topicIndex(tid); ti >= 0 {
				f.topics[ti].GoalCount++
			}
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: id, ResultID: id, Revision: 1, Summary: "已新建目标"})

		case uiprotocol.BoardActionUpdateGoal:
			idx := f.goalIndex(asString(args["goal_id"]))
			if idx < 0 {
				return &uiprotocol.Problem{Code: uiprotocol.CodeNotFound, Message: "目标不存在。"}
			}
			g := &f.goals[idx]
			g.Revision++
			g.SpecRevision++
			if v := asString(args["title"]); v != "" {
				g.Title = v
			}
			if v := asString(args["objective"]); v != "" {
				g.Objective = v
			}
			if v := asString(args["note"]); v != "" {
				g.Notes = append(g.Notes, v)
			}
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已更新目标"})

		case uiprotocol.BoardActionAppendGoal:
			idx := f.goalIndex(asString(args["goal_id"]))
			if idx < 0 {
				return &uiprotocol.Problem{Code: uiprotocol.CodeNotFound, Message: "目标不存在。"}
			}
			g := &f.goals[idx]
			g.Revision++
			if v := strings.TrimSpace(asString(args["objective"])); v != "" {
				if strings.TrimSpace(g.Objective) == "" {
					g.Objective = v
				} else {
					g.Objective = strings.TrimSpace(g.Objective) + "\n" + v
				}
			}
			if v := asString(args["note"]); v != "" {
				g.Notes = append(g.Notes, v)
			}
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已追加目标内容"})

		case uiprotocol.BoardActionPauseGoal:
			idx := f.goalIndex(asString(args["goal_id"]))
			g := &f.goals[idx]
			g.Revision++
			g.Status, g.StatusLabel = "paused", "已暂停"
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已暂停目标"})

		case uiprotocol.BoardActionResumeGoal:
			idx := f.goalIndex(asString(args["goal_id"]))
			g := &f.goals[idx]
			g.Revision++
			g.Status, g.StatusLabel = "active", "进行中"
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已恢复目标"})

		case uiprotocol.BoardActionCancelGoal:
			idx := f.goalIndex(asString(args["goal_id"]))
			g := &f.goals[idx]
			g.Revision++
			g.Status, g.StatusLabel = "canceled", "已取消"
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已取消目标"})

		case uiprotocol.BoardActionSelectSuite:
			idx := f.goalIndex(asString(args["goal_id"]))
			g := &f.goals[idx]
			sid := asString(args["suite_id"])
			for _, s := range f.suites {
				if s.SuiteID == sid {
					g.Revision++
					g.Suite = &uiprotocol.BoardSuiteBinding{SuiteID: s.SuiteID, SuiteRevision: s.SuiteRevision, Name: s.Name, Mode: s.Mode}
					return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已选用套件 " + s.Name})
				}
			}
			return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "不支持的套件。"}

		case uiprotocol.BoardActionStartWork:
			idx := f.goalIndex(asString(args["goal_id"]))
			g := &f.goals[idx]
			if g.Suite == nil {
				return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidState, Message: "请先选用预置套件。"}
			}
			if g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
				// 第一次触发缺少预算 -> 生成 text 预算问题
				if f.csBudgetAnswer[g.ID] == "" {
					f.nextQSeq++
					g.Revision++
					g.PendingQuestion = &uiprotocol.BoardQuestion{
						ID:               fmt.Sprintf("q-%d", f.nextQSeq),
						GoalID:           g.ID,
						GoalRevision:     g.Revision,
						QuestionRevision: 1,
						Kind:             "text",
						KindLabel:        "文本",
						Prompt:           "请补充顾客的预算上限（例如 300 元以内）",
						Purpose:          "售前选款需先明确预算上限，不查跨店商品",
						Status:           "pending",
					}
					return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "缺预算条件，已发起文本追问"})
				}
				// 已有预算 -> 生成草稿交付物 + score 评分问题
				f.nextDlvSeq++
				f.nextQSeq++
				g.Revision++
				dlv := uiprotocol.BoardDelivery{
					ID:            fmt.Sprintf("dlv-%d", f.nextDlvSeq),
					Version:       len(g.Deliveries) + 1,
					Kind:          "customer-service-draft",
					Status:        "ready",
					StatusLabel:   "待复核",
					Summary:       "300元以内通勤连衣裙推荐草稿",
					Draft:         "您好！根据您 " + f.csBudgetAnswer[g.ID] + " 的预算，推荐本店通勤纯棉连衣裙（269元，现货充足）。",
					EvidenceCount: 2,
					PendingChecks: []string{"请核对尺码库存后再发给顾客"},
					SourceNote:    "依据：本店商品目录 SKU-102（v2）与女装售前总纲预算规则",
					CreatedAt:     now,
				}
				g.Deliveries = append(g.Deliveries, dlv)
				g.PendingQuestion = &uiprotocol.BoardQuestion{
					ID:               fmt.Sprintf("q-%d", f.nextQSeq),
					GoalID:           g.ID,
					GoalRevision:     g.Revision,
					QuestionRevision: 1,
					Kind:             "score",
					KindLabel:        "评分",
					Prompt:           "请对这份待复核客服草稿打分（可跳过）",
					Score: &uiprotocol.BoardScoreSpec{
						Min:             0,
						Max:             5,
						Step:            1,
						AllowSkip:       true,
						Labels:          map[string]string{"0": "不可用", "5": "可直接发送"},
						DeliveryID:      dlv.ID,
						DeliveryVersion: dlv.Version,
					},
					Status: "pending",
				}
				return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已生成售前草稿并附评分问题"})
			}
			g.Revision++
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已启动编码业务通道"})

		case uiprotocol.BoardActionAnswerQuestion:
			idx := f.goalIndex(asString(args["goal_id"]))
			g := &f.goals[idx]
			if g.PendingQuestion == nil {
				return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidState, Message: "无待答问题。"}
			}
			q := g.PendingQuestion
			if q.Kind == "text" {
				f.csBudgetAnswer[g.ID] = asString(args["text"])
			}
			if q.Kind == "secret" {
				if canceled, _ := args["canceled"].(bool); !canceled {
					if f.onSecretAnswer != nil {
						if prob := f.onSecretAnswer(g, args); prob != nil {
							return prob
						}
					}
					if sv := asString(args["secret_value"]); sv != "" {
						f.secretsSeen = append(f.secretsSeen, sv)
					}
				}
			}
			if q.Kind == "score" {
				skipped, _ := args["skipped"].(bool)
				var valPtr *float64
				if v, ok := args["score_value"].(float64); ok {
					valPtr = &v
				}
				sc := uiprotocol.BoardScore{
					ID:              fmt.Sprintf("scr-%d", len(g.Scores)+1),
					DeliveryID:      q.Score.DeliveryID,
					DeliveryVersion: q.Score.DeliveryVersion,
					RaterKind:       "user",
					RaterLabel:      "用户",
					Skipped:         skipped,
					Value:           valPtr,
					Comment:         asString(args["score_comment"]),
					RecordedAt:      now,
				}
				g.Scores = append(g.Scores, sc)
			}
			g.Revision++
			g.PendingQuestion = nil
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已提交答复"})

		case uiprotocol.BoardActionCancelQuestion:
			idx := f.goalIndex(asString(args["goal_id"]))
			g := &f.goals[idx]
			g.Revision++
			g.PendingQuestion = nil
			return f.out(base, true, &uiprotocol.BoardReceipt{CommandID: cmdID, Operation: action, TargetID: g.ID, Revision: g.Revision, Summary: "已取消待答问题"})
		}
		return &uiprotocol.Problem{Code: uiprotocol.CodeInvalidArgument, Message: "不支持的动作。"}
	}
	return r
}

func boardCaps(bf *boardFake) uiprotocol.CapabilitiesOut {
	caps := chatCaps()
	caps.WorkspaceLabel = "demo-ws"
	caps.Board = uiprotocol.BoardCapabilities{
		Available: true,
		Suites:    append([]uiprotocol.BoardSuiteInfo(nil), bf.suites...),
	}
	return caps
}

func drainBoard(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		switch msg := c().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		case boardLoadMsg, boardApplyMsg, chatMsg, chatMenuMsg:
			next, more := m.Update(msg)
			*m = *next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		default:
			// 忽略 textinput.Blink 等无限计时消息
		}
	}
}

func boardPressKey(t *testing.T, m *model, msg tea.KeyPressMsg) {
	t.Helper()
	next, cmd := m.Update(msg)
	*m = *next.(*model)
	drainBoard(t, m, cmd)
}
