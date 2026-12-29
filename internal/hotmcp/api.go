// Package hotmcp 在受信主机名单和目标授权的交集内按需调用只读工具。
package hotmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Scope 仅取自宿主已核验的当前工程、目标、职业和本地导入记录。
type Scope struct {
	WorkspaceID, GoalID, SuiteID, Profession, SourceID, SHA256, Name string
}

// Tool 是可供模型选择的脱敏描述。Pin 由宿主核权，不能作为调用凭据。
type Tool struct {
	Name, Description, Pin string
	InputSchema            json.RawMessage
	ExactGoal              bool
}

func (t Tool) Same(other Tool) bool {
	return t.Pin != "" && t.Pin == other.Pin && t.Name == other.Name &&
		t.Description == other.Description && t.ExactGoal == other.ExactGoal && bytes.Equal(t.InputSchema, other.InputSchema)
}

var (
	ErrDenied      = errors.New("当前目标的只读工具未获授权、已撤销或版本发生变化")
	ErrArguments   = errors.New("工具请求不符合此项授权的输入范围")
	ErrUnavailable = errors.New("本机 MCP 服务不可用或响应不符合声明")
)

// Available 不启动进程、不建立会话，只核对本机声明与主机政策。空目标不可用。
func Available(ctx context.Context, workspace string, s Scope) []Tool {
	var result []Tool
	for _, candidate := range resolve(ctx, workspace, s) {
		result = append(result, candidate.tool)
	}
	return result
}

// Call 只处理当前轮选定的一项。current 必须复核活跃目标和该目标当前授权。
func Call(ctx context.Context, workspace string, s Scope, t Tool, args json.RawMessage, current func() bool) (string, error) {
	if current == nil || ctx.Err() != nil || !current() {
		return "", ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for _, candidate := range resolve(ctx, workspace, s) {
		if candidate.tool.Same(t) {
			valid := func() bool {
				if ctx.Err() != nil || !current() {
					return false
				}
				for _, live := range Available(ctx, workspace, s) {
					if live.Same(t) {
						return ctx.Err() == nil
					}
				}
				return false
			}
			return invoke(ctx, candidate, args, valid)
		}
	}
	return "", ErrDenied
}
