package suitemcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/interactionbridge"
	"teda/internal/resourceapi"
)

type sideTalkRequest struct {
	Target   askTarget                `json:"target"`
	Input    resourceapi.AskUserInput `json:"input"`
	QueuedAt time.Time                `json:"queued_at"`
}

type sideTalkReply struct {
	Target    askTarget `json:"target"`
	CommandID string    `json:"command_id"`
	SeenAt    time.Time `json:"seen_at"`
	Status    string    `json:"status"`
	Answer    string    `json:"answer,omitempty"`
}

func (g *gatewayAskFeedback) exchangeSideTalk(ctx context.Context, target askTarget, in resourceapi.AskUserInput) (*resourceapi.AskUserOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := filepath.Dir(g.path)
	prefix := filepath.Join(dir, "side-talk-"+in.CommandID)
	request, replayed, err := enqueueSideTalk(prefix+".request.json", sideTalkRequest{
		Target: target, Input: in, QueuedAt: time.Now().UTC(),
	})
	if err != nil {
		return nil, err
	}
	out := &resourceapi.AskUserOutput{
		Status: "pending", GoalID: g.binding.GoalID, QuestionID: in.CommandID,
		Question: in.Question, Options: in.Options, Replayed: replayed,
		Notice: "本机咨询已排队，等待已授权目标答复。", ConsultationSentAt: request.QueuedAt,
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	path := prefix + ".reply.json"
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	raw, err := interactionbridge.ReadPrivateRegularFile(path, 8192, "本机咨询答复")
	var reply sideTalkReply
	if err != nil || resourceapi.StrictDecodeJSON(raw, &reply) != nil ||
		reply.CommandID != in.CommandID || reply.Target != target || reply.SeenAt.Before(request.QueuedAt) ||
		reply.SeenAt.After(time.Now().UTC()) || len(reply.Answer) > 4000 {
		return out, resourceapi.NewProblem("DependencyUnavailable", "本机咨询答复不可用。")
	}
	switch reply.Status {
	case "answered":
		if strings.TrimSpace(reply.Answer) == "" {
			return out, resourceapi.NewProblem("DependencyUnavailable", "本机咨询答复为空。")
		}
		out.Answer = reply.Answer
		out.Notice = "已收到本机咨询答复。"
		out.ConsultationAnsweredAt = reply.SeenAt.UTC()
	case "declined":
		if reply.Answer != "" {
			return out, resourceapi.NewProblem("DependencyUnavailable", "本机咨询拒绝回执格式无效。")
		}
		out.Notice = "本机咨询目标已拒绝答复。"
	default:
		return out, resourceapi.NewProblem("DependencyUnavailable", "本机咨询答复状态无效。")
	}
	out.Status = reply.Status
	return out, nil
}

func enqueueSideTalk(path string, request sideTalkRequest) (sideTalkRequest, bool, error) {
	raw, err := json.Marshal(request)
	if err != nil || len(raw) > 16<<10 {
		return sideTalkRequest{}, false, resourceapi.NewProblem("BudgetExceeded", "本机咨询内容超出长度限制。")
	}
	err = publishSideTalk(path, raw)
	if err == nil {
		return request, false, nil
	}
	if errors.Is(err, os.ErrExist) {
		old, readErr := interactionbridge.ReadPrivateRegularFile(path, 16<<10, "本机咨询请求")
		var queued sideTalkRequest
		if readErr == nil && resourceapi.StrictDecodeJSON(old, &queued) == nil && !queued.QueuedAt.IsZero() {
			request.QueuedAt = queued.QueuedAt.UTC()
			expected, err := json.Marshal(request)
			if err == nil && bytes.Equal(old, expected) {
				return queued, true, nil
			}
		}
		return sideTalkRequest{}, false, resourceapi.NewProblem("RevisionConflict", "该逻辑提问号已有不同咨询内容。")
	}
	return sideTalkRequest{}, false, resourceapi.NewProblem("DependencyUnavailable", "无法写入本机咨询队列。")
}

func publishSideTalk(path string, payload []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".teda-side-talk-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(payload)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}
