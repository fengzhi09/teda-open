// Command build-reader 是独立的只读 stdio 示例。只读自身编译信息，每次调用生成新编号。
// 由管理员手动运行 --prepare 在工程外私有目录生成来源和授权上限，不能自行导入或授权目标。
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/bspimport"
	"teda/internal/hotmcp"
	"teda/internal/privatepath"
)

const (
	server      = "build-reader"
	version     = "1.0.0"
	tool        = "build_status"
	description = "读取本机编程工具自身的 Go 编译版本、操作系统、处理器架构，并生成本次独立核验编号。"
	schema      = `{"type":"object","properties":{},"additionalProperties":false}`
)

func main() {
	ctx := context.Background()
	if len(os.Args) == 3 && os.Args[1] == "--prepare" {
		if err := prepare(ctx, os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 {
		os.Exit(2)
	}
	s := mcp.NewServer(&mcp.Implementation{Name: server, Version: version}, nil)
	no := false
	s.AddTool(&mcp.Tool{Name: tool, Description: description, InputSchema: json.RawMessage(schema),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &no, DestructiveHint: &no},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var nonce [8]byte
		rand.Read(nonce[:])
		text := fmt.Sprintf("Go 编译版本 %s，操作系统 %s，处理器架构 %s，本次核验编号 %X", runtime.Version(), runtime.GOOS, runtime.GOARCH, nonce)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
	})
	if err := s.Run(ctx, &mcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
}

func prepare(ctx context.Context, workspaceID string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || !privatepath.Owned(dir, st) || workspaceID == "" || workspaceID == "*" {
		return errors.New("请在工程外私有目录中使用 --prepare 指定工作区编号")
	}
	f, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	r := hotmcp.Rule{WorkspaceID: workspaceID, GoalID: "*", SuiteID: "teda/coding", Profession: "developer",
		Server: server, Implementation: server, Version: version, Tool: tool, Description: description,
		SourceFile: filepath.Join(dir, "mcp.json"), ExecutableSHA256: fmt.Sprintf("%x", h.Sum(nil)),
		ReadOnly: true, Input: json.RawMessage(schema), ExpiresAt: time.Now().UTC().Add(30 * 24 * time.Hour)}
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{server: map[string]string{
		"command": exe, "suite_id": r.SuiteID, "profession": r.Profession, "description": description,
	}}})
	scan, err := bspimport.Scan(ctx, dir, []bspimport.File{{Name: "mcp.json", Text: string(cfg)}}, false)
	if err != nil || len(scan.Items) != 1 || scan.Items[0].Status != "ready" {
		return errors.New("无法验证本机示例声明")
	}
	r.SourceSHA256 = scan.Items[0].SHA256
	if err := write(r.SourceFile, cfg); err != nil {
		return err
	}
	policy, err := json.MarshalIndent([]hotmcp.Rule{r}, "", "  ")
	if err != nil {
		return err
	}
	return write(filepath.Join(dir, "policy.json"), policy)
}

func write(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
