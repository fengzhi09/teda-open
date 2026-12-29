package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"time"

	"teda/internal/interactionbridge"
)

func runSideTalk(args []string) error {
	fs := flag.NewFlagSet("teda-mcp side-talk", flag.ContinueOnError)
	server := fs.String("server", "", "已启用接手的回环网关地址")
	command := fs.String("command", "", "网关返回的逻辑提问号")
	action := fs.String("action", "inspect", "接手方操作：inspect、reply、accept、decline 或 resolve")
	tokenEnv := fs.String("token-env", "TEDA_SIDE_TALK_TOKEN", "接手方专用凭据的环境变量名")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || !slices.Contains([]string{"inspect", "reply", "accept", "decline", "resolve"}, *action) {
		return errors.New("接手方操作无效")
	}
	id, err := hex.DecodeString(*command)
	if err != nil || len(id) != 32 || hex.EncodeToString(id) != *command {
		return errors.New("逻辑提问号格式无效")
	}
	endpoint, err := interactionbridge.ValidateLoopbackURL(*server)
	if err != nil {
		return err
	}
	endpoint.Path = "/side-talk"
	token, err := requireEnvToken(*tokenEnv, "本机接手必须绑定接手方凭据")
	if err != nil {
		return err
	}
	payload := map[string]any{"action": *action, "command_id": *command}
	if *action == "reply" {
		var reply json.RawMessage
		if err := json.NewDecoder(io.LimitReader(os.Stdin, 16<<10)).Decode(&reply); err != nil {
			return errors.New("请从标准输入提供包含 status 和 answer 的咨询答复")
		}
		payload["reply"] = reply
	}
	input, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(input))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Transport:     &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("本机接手网关不可用")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("本机接手网关拒绝本次操作（HTTP %d）", resp.StatusCode)
	}
	var result json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return errors.New("本机接手网关返回了无效回执")
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}
