package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/l2config"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type candidateExportIdentifiers struct {
	Platform                  string `json:"platform,omitempty"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	TaskID                    string `json:"task_id"`
	ExpectedRun               string `json:"expected_run"`
	ExpectedCandidateID       string `json:"expected_candidate_id"`
	ExpectedPatchDigest       string `json:"expected_patch_digest"`
	ExpectedVerifierDigest    string `json:"expected_verifier_digest,omitempty"`
	ExpectedWorkspaceRef      string `json:"expected_workspace_ref"`
	ExpectedGoalID            string `json:"expected_goal_id"`
	RetryFailed               bool   `json:"retry_failed,omitempty"`
}

// runCandidateExport 只接受 --config 与 stdin 上的精确绑定标识 JSON；不接收路径、命令、镜像或产物输入。
func runCandidateExport(args []string, input io.Reader, output io.Writer) error {
	flags := flag.NewFlagSet("candidate-export", flag.ContinueOnError)
	configPath := flags.String("config", "", "受信后台配置")
	connectionPath := flags.String("connection", "", "私有连接文件，默认为 --config 同目录的 connection.json")
	platformFlag := flags.String("platform", "", "显式导出平台：android（默认）或 web")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || flags.NArg() > 0 {
		return errors.New("用法：teda-backend candidate-export --config PATH [--connection PATH] [--platform android|web] < IDENTIFIERS.json")
	}
	cfg, err := l2config.Load(*configPath)
	if err != nil {
		return err
	}
	connPath := *connectionPath
	if connPath == "" {
		connPath = filepath.Join(cfg.Base(), "connection.json")
	}
	conn, err := l2config.ReadConnection(connPath)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(input, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		return errors.New("读取候选导出标识失败或超出上限")
	}
	var ids candidateExportIdentifiers
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ids); err != nil {
		return errors.New("候选导出标识 JSON 不合法")
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("候选导出标识 JSON 含多余内容")
	}
	platform := ids.Platform
	if *platformFlag != "" {
		if platform != "" && platform != *platformFlag {
			return errors.New("命令行与 JSON 指定的导出平台不一致")
		}
		platform = *platformFlag
	}
	if platform == "" {
		platform = uiprotocol.CandidateExportPlatformAndroid
	}
	if platform != uiprotocol.CandidateExportPlatformAndroid && platform != uiprotocol.CandidateExportPlatformWeb {
		return errors.New("候选导出平台只支持 android 或 web")
	}
	client, err := uiclient.New(uiclient.Config{URL: conn.URL, Token: conn.Token, InstanceID: conn.BackendInstanceID, Timeout: 25 * time.Minute})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	argsOut := uiprotocol.TaskCandidateExportArgs{
		Platform: platform,
		TaskCandidateDeliveryArgs: uiprotocol.TaskCandidateDeliveryArgs{
			ExpectedBackendInstanceID: ids.ExpectedBackendInstanceID,
			TaskID:                    ids.TaskID,
			ExpectedRun:               ids.ExpectedRun,
			ExpectedCandidateID:       ids.ExpectedCandidateID,
			ExpectedPatchDigest:       ids.ExpectedPatchDigest,
			ExpectedVerifierDigest:    ids.ExpectedVerifierDigest,
			ExpectedWorkspaceRef:      ids.ExpectedWorkspaceRef,
			ExpectedGoalID:            ids.ExpectedGoalID,
		},
		RetryFailed: ids.RetryFailed,
	}
	out, err := client.ExportTaskCandidateAndroid(ctx, argsOut)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(output)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return err
	}
	return nil
}
