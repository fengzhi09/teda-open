package l3model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Message 是 OpenAI chat/completions 的单条对话消息。
type Message struct {
	Role             string `json:"role"`
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// Usage 记录模型返回的 Token 用量与耗时。
type Usage struct {
	PromptTokens     int    `json:"prompt_tokens,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	TotalTokens      int    `json:"total_tokens,omitempty"`
	ElapsedMS        int64  `json:"elapsed_ms,omitempty"`
	Model            string `json:"model,omitempty"`
}

// ChatResult 是单轮流式对话的结算结果。
type ChatResult struct {
	Content          string
	ReasoningContent string
	FinishReason     string
	Usage            Usage
}

// Client 是 OpenAI chat/completions 兼容流式客户端。
type Client struct {
	endpoint   string
	model      string
	apiKey     string
	httpClient *http.Client
	timeout    time.Duration
}

// NewClient 根据已校验的 ModelConfig 创建客户端。
func NewClient(cfg ModelConfig, httpClient *http.Client) (*Client, error) {
	ep, err := ChatCompletionsEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("l3model: 未指定模型名称")
	}
	hc := httpClient
	if hc == nil {
		hc = &http.Client{
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   DefaultDialTimeout,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout:   DefaultDialTimeout,
				ResponseHeaderTimeout: 0, // 不对慢首字推理模型施加产品硬门槛，由 ctx 控制
			},
		}
	}
	var timeout time.Duration
	if cfg.TimeoutSeconds > 0 {
		timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return &Client{
		endpoint:   ep,
		model:      model,
		apiKey:     strings.TrimSpace(cfg.APIKey),
		httpClient: hc,
		timeout:    timeout,
	}, nil
}

// WithoutRedirects pins a call carrying private material to its configured endpoint.
func (c *Client) WithoutRedirects() *Client {
	pinned := *c
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	pinned.httpClient = &client
	return &pinned
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatCompletionRequest struct {
	Model                 string          `json:"model"`
	Messages              []Message       `json:"messages"`
	Stream                bool            `json:"stream"`
	StreamOptions         *streamOptions  `json:"stream_options,omitempty"`
	ResponseFormat        *responseFormat `json:"response_format,omitempty"`
	Temperature           *int            `json:"temperature,omitempty"`
	MaxTokens             int             `json:"max_tokens,omitempty"`
	ReasoningBudgetTokens int             `json:"reasoning_budget_tokens,omitempty"`
}

type responseFormat struct {
	Type   string               `json:"type"`
	Schema structuredChatSchema `json:"json_schema"`
}

type structuredChatSchema struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

type apiUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type streamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
		} `json:"delta"`
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *apiUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// StreamChat 发起一次流式 chat/completions 请求；每收到文本增量就调用 onDelta。
// 若 onDelta 返回错误或 ctx 被取消，立即中止请求。错误文本绝不包含 API 密钥。
func (c *Client) StreamChat(ctx context.Context, messages []Message, onDelta func(delta string) error) (ChatResult, error) {
	return c.StreamChatWithThinking(ctx, messages, onDelta, nil)
}

// StreamChatWithThinking 发起流式请求；除正文 delta 外，收到 reasoning_content/reasoning 分片时
// 回调字节数心跳 onThinking，并在 ChatResult.ReasoningContent 中返回脱敏后的完整思考链（不混入正文）。
func (c *Client) StreamChatWithThinking(ctx context.Context, messages []Message, onDelta func(delta string) error, onThinking func(bytes int)) (ChatResult, error) {
	return c.chatWithThinking(ctx, chatCompletionRequest{Messages: messages, Stream: true, StreamOptions: &streamOptions{IncludeUsage: true}}, onDelta, onThinking)
}

// CompleteStructuredChat requests one JSON value under a developer-supplied schema.
func (c *Client) CompleteStructuredChat(ctx context.Context, messages []Message, name string, schema json.RawMessage, maxTokens int, onDelta func(string) error) (ChatResult, error) {
	return c.structuredChat(ctx, messages, name, schema, maxTokens, 0, false, onDelta)
}

// StreamStructuredChat requests streaming JSON under the same structured output contract.
// onDelta receives only streamed text. A provider's complete JSON response remains available in ChatResult.
func (c *Client) StreamStructuredChat(ctx context.Context, messages []Message, name string, schema json.RawMessage, maxTokens, reasoningBudgetTokens int, onDelta func(string) error) (ChatResult, error) {
	if reasoningBudgetTokens < 0 || reasoningBudgetTokens >= maxTokens {
		reasoningBudgetTokens = 0
	}
	return c.structuredChat(ctx, messages, name, schema, maxTokens, reasoningBudgetTokens, true, onDelta)
}

func (c *Client) structuredChat(ctx context.Context, messages []Message, name string, schema json.RawMessage, maxTokens, reasoningBudgetTokens int, stream bool, onDelta func(string) error) (ChatResult, error) {
	temperature := 0
	return c.chat(ctx, chatCompletionRequest{
		Messages: messages, MaxTokens: maxTokens, Temperature: &temperature, Stream: stream,
		ReasoningBudgetTokens: reasoningBudgetTokens,
		ResponseFormat:        &responseFormat{Type: "json_schema", Schema: structuredChatSchema{Name: name, Strict: true, Schema: schema}},
	}, onDelta)
}

func (c *Client) chat(ctx context.Context, reqBody chatCompletionRequest, onDelta func(string) error) (ChatResult, error) {
	return c.chatWithThinking(ctx, reqBody, onDelta, nil)
}

func (c *Client) chatWithThinking(ctx context.Context, reqBody chatCompletionRequest, onDelta func(string) error, onThinking func(int)) (ChatResult, error) {
	if c == nil {
		return ChatResult{}, errors.New("l3model: 客户端未初始化")
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	started := time.Now()
	reqBody.Model = c.model
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return ChatResult{}, errors.New("l3model: 无法编码模型请求")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return ChatResult{}, errors.New("l3model: 无法构造模型请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ChatResult{}, ctx.Err()
		}
		return ChatResult{}, errors.New("l3model: 无法连接独立模型服务")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ChatResult{}, c.httpStatusError(resp)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
		if reqBody.Stream && reqBody.ResponseFormat != nil {
			onDelta = nil
		}
		return c.readJSONResponse(resp.Body, started, onDelta, onThinking)
	}
	return c.readSSEResponse(ctx, resp.Body, started, onDelta, onThinking)
}

func (c *Client) httpStatusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var parsed struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := ""
	if json.Unmarshal(body, &parsed) == nil && parsed.Error != nil {
		msg = c.sanitize(parsed.Error.Message)
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("l3model: 独立模型鉴权失败（HTTP %d）", resp.StatusCode)
	case http.StatusTooManyRequests:
		return fmt.Errorf("l3model: 独立模型请求受限（HTTP %d）", resp.StatusCode)
	default:
		if msg != "" {
			return fmt.Errorf("l3model: 独立模型返回错误（HTTP %d）：%s", resp.StatusCode, msg)
		}
		return fmt.Errorf("l3model: 独立模型返回错误（HTTP %d）", resp.StatusCode)
	}
}

func (c *Client) readJSONResponse(r io.Reader, started time.Time, onDelta func(string) error, onThinking func(int)) (ChatResult, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxResponseLineBytes))
	if err != nil {
		return ChatResult{}, errors.New("l3model: 读取独立模型响应失败")
	}
	var chunk streamChunk
	if err := json.Unmarshal(body, &chunk); err != nil {
		return ChatResult{}, errors.New("l3model: 独立模型返回了无法解析的 JSON")
	}
	if chunk.Error != nil {
		return ChatResult{}, fmt.Errorf("l3model: 独立模型返回错误：%s", c.sanitize(chunk.Error.Message))
	}
	res := ChatResult{
		Usage: Usage{
			ElapsedMS: time.Since(started).Milliseconds(),
			Model:     c.model,
		},
	}
	if chunk.Model != "" {
		res.Usage.Model = chunk.Model
	}
	if chunk.Usage != nil {
		res.Usage.PromptTokens = chunk.Usage.PromptTokens
		res.Usage.CompletionTokens = chunk.Usage.CompletionTokens
		res.Usage.TotalTokens = chunk.Usage.TotalTokens
	}
	if len(chunk.Choices) > 0 {
		text := chunk.Choices[0].Message.Content
		if text == "" {
			text = chunk.Choices[0].Delta.Content
		}
		res.Content = text
		res.FinishReason = chunk.Choices[0].FinishReason
		thinking := chunk.Choices[0].Message.ReasoningContent
		if thinking == "" {
			thinking = chunk.Choices[0].Message.Reasoning
		}
		if thinking == "" {
			thinking = chunk.Choices[0].Delta.ReasoningContent
		}
		if thinking == "" {
			thinking = chunk.Choices[0].Delta.Reasoning
		}
		if thinking != "" {
			res.ReasoningContent = c.redactReasoning(thinking)
			if onThinking != nil {
				onThinking(len(thinking))
			}
		}
		if text != "" && onDelta != nil {
			if err := onDelta(text); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

func (c *Client) readSSEResponse(ctx context.Context, r io.Reader, started time.Time, onDelta func(string) error, onThinking func(int)) (ChatResult, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), MaxResponseLineBytes)

	var content, reasoning strings.Builder
	res := ChatResult{
		Usage: Usage{
			Model: c.model,
		},
	}
	settle := func(err error) (ChatResult, error) {
		res.Content = content.String()
		res.ReasoningContent = c.redactReasoning(reasoning.String())
		res.Usage.ElapsedMS = time.Since(started).Milliseconds()
		return res, err
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return settle(ctx.Err())
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			return settle(nil)
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return res, errors.New("l3model: 独立模型流式分片格式无效")
		}
		if chunk.Error != nil {
			return res, fmt.Errorf("l3model: 独立模型返回错误：%s", c.sanitize(chunk.Error.Message))
		}
		if chunk.Model != "" {
			res.Usage.Model = chunk.Model
		}
		if chunk.Usage != nil {
			res.Usage.PromptTokens = chunk.Usage.PromptTokens
			res.Usage.CompletionTokens = chunk.Usage.CompletionTokens
			res.Usage.TotalTokens = chunk.Usage.TotalTokens
		}
		if len(chunk.Choices) > 0 {
			thinking := chunk.Choices[0].Delta.ReasoningContent
			if thinking == "" {
				thinking = chunk.Choices[0].Delta.Reasoning
			}
			if thinking == "" {
				thinking = chunk.Choices[0].Message.ReasoningContent
				if thinking == "" {
					thinking = chunk.Choices[0].Message.Reasoning
				}
			}
			if thinking != "" {
				reasoning.WriteString(thinking)
				if onThinking != nil {
					onThinking(len(thinking))
				}
			}
			delta := chunk.Choices[0].Delta.Content
			if delta != "" {
				content.WriteString(delta)
				if onDelta != nil {
					if err := onDelta(delta); err != nil {
						return settle(err)
					}
				}
			}
			if reason := strings.TrimSpace(chunk.Choices[0].FinishReason); reason != "" {
				res.FinishReason = reason
			}
		}
	}
	if scanner.Err() != nil || res.FinishReason == "" {
		if ctx.Err() != nil {
			return settle(ctx.Err())
		}
		return settle(errors.New("l3model: 独立模型流式连接中断"))
	}
	return settle(nil)
}

func (c *Client) redactReasoning(s string) string {
	if c.apiKey != "" && strings.Contains(s, c.apiKey) {
		s = strings.ReplaceAll(s, c.apiKey, "[REDACTED]")
	}
	return s
}

func (c *Client) sanitize(msg string) string {
	msg = strings.TrimSpace(msg)
	if c.apiKey != "" && strings.Contains(msg, c.apiKey) {
		msg = strings.ReplaceAll(msg, c.apiKey, "[REDACTED]")
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}
