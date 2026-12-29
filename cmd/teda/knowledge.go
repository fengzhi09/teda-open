package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/knowledge"
)

// runKnowledge 提供知识服务与私有经验子命令。
func runKnowledge(args []string) error {
	if len(args) == 0 {
		return errors.New("knowledge 需要子命令：init、serve、mcp 或 experience")
	}
	switch args[0] {
	case "init":
		return runKnowledgeInit(args[1:])
	case "serve":
		return runKnowledgeServe(args[1:])
	case "mcp":
		return runKnowledgeMCP(args[1:])
	case "experience":
		return runKnowledgeExperience(args[1:])
	default:
		return fmt.Errorf("未知 knowledge 子命令 %q", args[0])
	}
}

func newService(catalogPath string) (*knowledge.Service, error) {
	if catalogPath == "" {
		return nil, errors.New("必须提供 --catalog")
	}
	return knowledge.NewService(knowledge.NewStore(catalogPath))
}

func stderrLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}

func runKnowledgeInit(args []string) error {
	set := newFlagSet("knowledge init")
	dir := set.String("dir", "", "新目录路径")
	helped, err := parseArgs(set, args)
	if helped {
		return nil
	}
	if err != nil {
		return err
	}
	result, err := knowledge.InitCatalog(*dir)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	if err := encoder.Encode(result); err != nil {
		return err
	}
	if !result.Created {
		fmt.Fprintln(os.Stderr, "catalog.json 已存在，未覆盖。")
	}
	return nil
}

func runKnowledgeServe(args []string) error {
	set := newFlagSet("knowledge serve")
	catalogPath := set.String("catalog", "", "目录文件路径")
	listen := set.String("listen", "127.0.0.1:8787", "监听地址，只允许回环")
	helped, err := parseArgs(set, args)
	if helped {
		return nil
	}
	if err != nil {
		return err
	}
	service, err := newService(*catalogPath)
	if err != nil {
		return err
	}
	state, err := service.Current()
	if err != nil {
		return fmt.Errorf("目录不可用：%w", err)
	}
	if err := knowledge.ValidateCredentials(state); err != nil {
		return err
	}
	if err := knowledge.ValidateListen(*listen); err != nil {
		return err
	}
	handler, err := service.Routes(knowledge.DefaultRoutesOptions(stderrLogger()))
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return errors.New("无法监听指定地址")
	}
	encoder := json.NewEncoder(os.Stdout)
	if err := encoder.Encode(knowledge.NewReadiness(listener.Addr())); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return knowledge.Serve(ctx, listener, handler)
}

func runKnowledgeMCP(args []string) error {
	set := newFlagSet("knowledge mcp")
	catalogPath := set.String("catalog", "", "目录文件路径")
	credentialEnv := set.String("credential-env", knowledge.DefaultCredentialEnv, "启动器提供凭据的环境变量名")
	helped, err := parseArgs(set, args)
	if helped {
		return nil
	}
	if err != nil {
		return err
	}
	service, err := newService(*catalogPath)
	if err != nil {
		return err
	}
	server, err := service.StdioServer(stderrLogger(), *credentialEnv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return server.Run(ctx, &mcp.StdioTransport{})
}
