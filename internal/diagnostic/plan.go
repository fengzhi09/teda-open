package diagnostic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"teda/internal/roleprompt"

	"teda/internal/session"
)

// ErrReplyRejected 表示模型结论没有通过输出校验；调用方不得据此重试或采纳。
var ErrReplyRejected = errors.New("模型结论未通过校验")

type modelConfig struct {
	base     string
	name     string
	key      string
	endpoint string
	host     string
	stamp    string
}

// configStamp 是模型配置的单向指纹，只用于判断配置是否变化，不还原任何一项。
func configStamp(base, name, key string) string {
	sum := sha256.Sum256([]byte(base + "\x00" + name + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

func readModelConfig() (modelConfig, error) {
	base := strings.TrimSpace(os.Getenv("TEDA_MODEL_BASE_URL"))
	name := strings.TrimSpace(os.Getenv("TEDA_MODEL_NAME"))
	key := strings.TrimSpace(os.Getenv("TEDA_MODEL_API_KEY"))
	if base == "" || name == "" {
		return modelConfig{}, errors.New("未配置模型：需要 TEDA_MODEL_BASE_URL 和 TEDA_MODEL_NAME")
	}
	endpoint, err := modelEndpoint(base)
	if err != nil {
		return modelConfig{}, err
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return modelConfig{}, errors.New("模型地址无效")
	}
	return modelConfig{
		base:     base,
		name:     name,
		key:      key,
		endpoint: endpoint,
		host:     u.Host,
		stamp:    configStamp(base, name, key),
	}, nil
}

// ModelConfigured 只回答模型是否已配置，不暴露地址、名称或凭据。
func ModelConfigured() bool {
	_, err := readModelConfig()
	return err == nil
}

// PreparedAnalysis 冻结一次模型分析的全部输入：同一快照与回合、真正发送的引用、
// 脱敏摘录、最终请求字节、目标与配置指纹。准备阶段不发出任何请求。
// 它只由后台持有；对外只暴露安全访问器，请求体与凭据始终是私有的。
type PreparedAnalysis struct {
	snap     *session.Snapshot
	turn     int
	refs     []session.EvidenceRef
	sent     map[int]bool
	body     []byte
	endpoint string
	host     string
	model    string
	key      string
	stamp    string
	digest   string
}

// PrepareAnalysis 选出证据、构造并冻结请求；缺配置或没有可发送证据时直接拒绝，不猜测模型或地址。
func PrepareAnalysis(s *session.Snapshot, turn int) (*PreparedAnalysis, error) {
	if s == nil {
		return nil, errors.New("没有可分析的快照")
	}
	cfg, err := readModelConfig()
	if err != nil {
		return nil, err
	}
	refs := SemanticRefs(s, turn)
	if len(refs) == 0 {
		return nil, errors.New("没有可发送的证据行，已拒绝调用模型")
	}
	excerpts, sent, err := buildExcerpts(s, refs)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(chatRequest{
		Model: cfg.name,
		Messages: []chatMessage{
			{Role: "system", Content: roleprompt.WithGuide("diagnostic", systemPrompt)},
			{Role: "user", Content: userPrompt + "\n" + excerpts},
		},
		Stream: false,
	})
	if err != nil {
		return nil, fmt.Errorf("构造模型请求失败：%w", err)
	}
	if len(body) > maxRequestBytes {
		return nil, fmt.Errorf("模型请求 %d 字节，超过上限 %d 字节", len(body), maxRequestBytes)
	}
	sentRefs := make([]session.EvidenceRef, 0, len(sent))
	for _, r := range refs {
		if sent[r.Line] {
			sentRefs = append(sentRefs, r)
		}
	}
	sum := sha256.Sum256(body)
	return &PreparedAnalysis{
		snap:     s,
		turn:     turn,
		refs:     sentRefs,
		sent:     sent,
		body:     body,
		endpoint: cfg.endpoint,
		host:     cfg.host,
		model:    cfg.name,
		key:      cfg.key,
		stamp:    cfg.stamp,
		digest:   hex.EncodeToString(sum[:]),
	}, nil
}

// Refs 返回真正进入请求的证据引用副本。
func (p *PreparedAnalysis) Refs() []session.EvidenceRef {
	if p == nil {
		return nil
	}
	out := make([]session.EvidenceRef, len(p.refs))
	copy(out, p.refs)
	return out
}

// Digest 是冻结请求体的 sha256。
func (p *PreparedAnalysis) Digest() string { return p.digest }

// Destination 只给目标主机，不含路径、查询与凭据。
func (p *PreparedAnalysis) Destination() string { return p.host }

// Model 是本次请求使用的模型名。
func (p *PreparedAnalysis) Model() string { return p.model }

// Stamp 是准备时的配置指纹。
func (p *PreparedAnalysis) Stamp() string { return p.stamp }

// SnapshotID 是被冻结快照的内容摘要。
func (p *PreparedAnalysis) SnapshotID() string {
	if p == nil || p.snap == nil {
		return ""
	}
	return p.snap.ID
}

// Turn 是被冻结的回合。
func (p *PreparedAnalysis) Turn() int { return p.turn }

// RequestBytes 是冻结请求体的字节数。
func (p *PreparedAnalysis) RequestBytes() int { return len(p.body) }

// CurrentConfigMatches 判断当前模型配置是否仍与准备时一致。
func (p *PreparedAnalysis) CurrentConfigMatches() bool {
	if p == nil {
		return false
	}
	cfg, err := readModelConfig()
	return err == nil && cfg.stamp == p.stamp && cfg.endpoint == p.endpoint
}

// Send 用准备时冻结的请求体发送一次，不重算摘录，也不自动重试。
func (p *PreparedAnalysis) Send(ctx context.Context) (Report, error) {
	if p == nil || p.snap == nil {
		return Report{}, errors.New("没有可发送的模型准备")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(p.body))
	if err != nil {
		return Report{}, fmt.Errorf("构造模型请求失败：%w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	client := &http.Client{
		Timeout: modelTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("模型响应不允许重定向")
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return Report{}, fmt.Errorf("调用模型失败：%w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return Report{}, fmt.Errorf("读取模型响应失败：%w", err)
	}
	if len(data) > maxResponseBytes {
		return Report{}, fmt.Errorf("模型响应超过上限 %d 字节", maxResponseBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return Report{}, fmt.Errorf("模型返回状态码 %d", resp.StatusCode)
	}
	return parseModelReply(p.snap, p.turn, p.sent, data)
}

// parseModelReply 只接受 Inference 结论，且引用的行必须是本次实际发送的证据行。
func parseModelReply(s *session.Snapshot, turn int, sent map[int]bool, data []byte) (Report, error) {
	var env chatResponse
	if err := json.Unmarshal(data, &env); err != nil {
		return Report{}, fmt.Errorf("模型响应不是合法 JSON：%w", err)
	}
	if env.Error != nil {
		return Report{}, fmt.Errorf("模型返回错误：%s", env.Error.Message)
	}
	if len(env.Choices) == 0 {
		return Report{}, errors.New("模型响应没有内容")
	}
	content := strings.TrimSpace(env.Choices[0].Message.Content)
	if content == "" {
		return Report{}, errors.New("模型响应内容为空")
	}

	dec := json.NewDecoder(strings.NewReader(content))
	dec.DisallowUnknownFields()
	var reply modelReply
	if err := dec.Decode(&reply); err != nil {
		return Report{}, fmt.Errorf("%w：模型结论不是合法 JSON 或含未知字段", ErrReplyRejected)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Report{}, fmt.Errorf("%w：模型结论在 JSON 之后还有多余内容", ErrReplyRejected)
	}
	if len(reply.Findings) == 0 {
		return Report{}, fmt.Errorf("%w：模型没有给出任何结论", ErrReplyRejected)
	}
	if len(reply.Findings) > maxModelFindings {
		return Report{}, fmt.Errorf("%w：模型结论 %d 条，超过上限 %d 条", ErrReplyRejected, len(reply.Findings), maxModelFindings)
	}

	findings := make([]Finding, 0, len(reply.Findings))
	for _, f := range reply.Findings {
		if f.Level != string(Inference) {
			return Report{}, fmt.Errorf("%w：模型只允许给出 inference 结论，收到 %q", ErrReplyRejected, f.Level)
		}
		if strings.TrimSpace(f.Title) == "" || strings.TrimSpace(f.Detail) == "" {
			return Report{}, fmt.Errorf("%w：模型结论缺少标题或说明", ErrReplyRejected)
		}
		if len(f.Lines) == 0 {
			return Report{}, fmt.Errorf("%w：模型结论没有引用证据行", ErrReplyRejected)
		}
		var out []session.EvidenceRef
		for _, ln := range f.Lines {
			if !sent[ln] {
				return Report{}, fmt.Errorf("%w：模型引用了未发送或超出范围的行：%d", ErrReplyRejected, ln)
			}
			ev, ok := s.EventAt(session.EvidenceRef{SnapshotID: s.ID, Line: ln})
			if !ok {
				return Report{}, fmt.Errorf("%w：模型引用了不存在的证据行：%d", ErrReplyRejected, ln)
			}
			out = append(out, ev.Ref)
		}
		findings = append(findings, Finding{
			Level:  Inference,
			Title:  session.SafeText(session.Redact(f.Title)),
			Detail: session.SafeText(session.Redact(f.Detail)),
			Refs:   out,
		})
	}
	return Report{
		Turn:     turn,
		Findings: findings,
		Summary:  fmt.Sprintf("模型推断 %d 条（仅 Inference，证据来自本次发送的摘录）", len(findings)),
	}, nil
}
