package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"teda/internal/bumcp"
)

func runBUMCP(args []string) error {
	fs := flag.NewFlagSet("teda-mcp bu-mcp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	role := fs.String("role", "", "Bot 角色：仅允许 verifier、observer、presales")
	screenshotDir := fs.String("screenshot-dir", "", "可选截图保存目录（默认系统临时目录下按角色隔离）")
	sessionName := fs.String("session", "", "可选底层浏览器会话名（用于隔离并行实例）")
	var origins stringListFlag
	fs.Var(&origins, "allow-origin", "允许访问的 Origin（可重复传入，如 http://127.0.0.1:18766），必填")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if err := bumcp.ValidateBotRole(*role); err != nil {
		return err
	}
	if len(origins) == 0 {
		return errors.New("bu-mcp 必须显式指定至少一个 --allow-origin（拒绝空白 Origin 配置）")
	}
	for _, o := range origins {
		if strings.TrimSpace(o) == "" {
			return errors.New("bu-mcp --allow-origin 不能为空白字符串")
		}
	}
	srv, err := bumcp.NewServer(bumcp.Config{
		AllowedOrigins: []string(origins),
		BotRole:        strings.TrimSpace(*role),
		ScreenshotDir:  *screenshotDir,
		SessionName:    *sessionName,
	})
	if err != nil {
		return fmt.Errorf("初始化 bu-mcp 失败: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.ServeStdio(ctx)
}
