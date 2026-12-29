package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"teda/internal/resourceapi"
)

func runProjectFile(ctx context.Context, args []string, out io.Writer) error {
	const usage = "用法：teda project-file <inspect|read|copy|receipt> --gateway <回环地址:端口> --grant <授权> [--operation <操作>] [--sha256 <摘要> --read-generation <读代次> --write-generation <写代次>] [--token-env <环境变量名>]"
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	flags := newFlagSet("project-file " + args[0])
	address := flags.String("gateway", "", "本机项目文件网关监听地址")
	grant := flags.String("grant", "", "受信宿主登记的文件授权")
	operation := flags.String("operation", "", "同一复制操作的稳定标识")
	digest := flags.String("sha256", "", "已核对的文件摘要")
	readGeneration := flags.String("read-generation", "", "已核对的读取授权代次")
	writeGeneration := flags.String("write-generation", "", "已核对的写入授权代次")
	tokenEnv := flags.String("token-env", resourceapi.DefaultTokenEnv, "项目文件网关凭据环境变量名")
	help, err := parseArgs(flags, args[1:])
	if err != nil {
		return err
	}
	if help {
		_, err := fmt.Fprintln(out, usage)
		return err
	}
	host, port, err := net.SplitHostPort(*address)
	if err != nil || !net.ParseIP(host).IsLoopback() || port == "" {
		return errors.New("需要回环 IP 和项目文件网关端口")
	}
	token := strings.TrimSpace(os.Getenv(*tokenEnv))
	if token == "" {
		return errors.New("缺少项目文件网关凭据")
	}
	var function string
	var input any
	switch args[0] {
	case "inspect":
		function, input = resourceapi.FuncProjectFileInspect, resourceapi.ProjectFileInput{GrantID: *grant}
	case "read":
		function, input = resourceapi.FuncProjectFileRead, resourceapi.ProjectFileReadInput{
			GrantID: *grant, ExpectedSHA256: *digest, ExpectedReadGeneration: *readGeneration,
		}
	case "copy":
		function, input = resourceapi.FuncProjectFileCopy, resourceapi.ProjectFileTransferInput{
			GrantID: *grant, OperationID: *operation, ExpectedSHA256: *digest,
			ExpectedReadGeneration: *readGeneration, ExpectedWriteGeneration: *writeGeneration,
		}
	case "receipt":
		function, input = resourceapi.FuncProjectFileReceipt, resourceapi.ProjectFileCopyInput{GrantID: *grant, OperationID: *operation}
	default:
		return errors.New("未知项目文件操作")
	}
	body, err := json.Marshal(map[string]any{"func_name": function, "func_args": input})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+net.JoinHostPort(host, port)+"/api/func_routes", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("项目文件网关不可用")
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil || !json.Valid(raw) {
		return errors.New("无法读取项目文件网关响应")
	}
	if res.StatusCode != http.StatusOK {
		var problem struct {
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(raw, &problem)
		return fmt.Errorf("项目文件网关拒绝请求（%d）%s", res.StatusCode, redactSafeText(problem.Detail))
	}
	_, err = out.Write(raw)
	return err
}
