package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"strings"

	"teda/internal/resource"
	"teda/internal/suitebilling"
)

const suiteBillingHelp = `本机套件权益与账单预览

teda suite-billing preview --workspace-id ID [--state-dir DIR]
teda suite-billing call --workspace-id ID --invocation-id ID [--state-dir DIR]
teda suite-billing <grant-feature|hold|revoke-feature|release> --plan FILE [--state-dir DIR] [--confirm-sha256 DIGEST]
teda suite-billing adjust --workspace-id ID --plan FILE [--state-dir DIR] [--confirm-sha256 DIGEST]

状态目录与受信后台的 --suite-billing-dir 或 TEDA_SUITE_BILLING_DIR 一致。
首次提交计划时省略 --confirm-sha256 查看待确认内容及摘要。核对后使用同一计划和摘要提交。
grant-feature 计划包括 workspace、feature、authorization、price_revision、currency、minor，expires_at 可选。
hold 计划包括 workspace、suite、feature、authorization、price、call_limit，expires_at 可选。
suite 对象包含 publisher_id 和 suite_id。price 对象包含 revision、currency、holding_minor 和 call_minor。
revoke-feature 计划包括 workspace、feature、authorization 和 evidence。release 用 suite 替代 feature。
adjust 计划绑定 workspace、invocation_id、receipt_id、command_id、price_revision、currency、
expected_revision、delta_minor、evidence 和 reason。首次更正的 expected_revision 为 0。
工作区参数须与原单一致，由可访问私有账本的宿主操作者确认。
负数抵减原单，正数可恢复已经抵减的金额。用 call 核对原单及当前修订。
金额单位为货币最小单位，账单仅供本机预览。
`

type billingFeatureRevocation struct {
	Workspace     string `json:"workspace"`
	Feature       string `json:"feature"`
	Authorization string `json:"authorization"`
	Evidence      string `json:"evidence"`
}

type billingHoldingRevocation struct {
	Workspace     string            `json:"workspace"`
	Suite         resource.SuiteKey `json:"suite"`
	Authorization string            `json:"authorization"`
	Evidence      string            `json:"evidence"`
}

type suiteBillingCommand struct {
	plan    any
	apply   func(context.Context, *suitebilling.Store) error
	preview func(context.Context, *suitebilling.Store) (any, error)
}

func suiteBillingCommandFor(action, operator string) (suiteBillingCommand, error) {
	switch action {
	case "grant-feature":
		plan := new(suitebilling.FeatureGrant)
		return suiteBillingCommand{plan: plan, apply: func(ctx context.Context, ledger *suitebilling.Store) error {
			return ledger.ConfigureFeature(ctx, *plan)
		}}, nil
	case "hold":
		plan := new(suitebilling.Holding)
		return suiteBillingCommand{plan: plan, apply: func(ctx context.Context, ledger *suitebilling.Store) error {
			return ledger.ConfigureHolding(ctx, *plan)
		}}, nil
	case "revoke-feature":
		plan := new(billingFeatureRevocation)
		return suiteBillingCommand{plan: plan, apply: func(ctx context.Context, ledger *suitebilling.Store) error {
			return ledger.RevokeFeature(ctx, plan.Workspace, plan.Feature, plan.Authorization, plan.Evidence)
		}}, nil
	case "release":
		plan := new(billingHoldingRevocation)
		return suiteBillingCommand{plan: plan, apply: func(ctx context.Context, ledger *suitebilling.Store) error {
			return ledger.RevokeHolding(ctx, plan.Workspace, plan.Suite, plan.Authorization, plan.Evidence)
		}}, nil
	case "adjust":
		plan := new(suitebilling.AdjustmentPlan)
		return suiteBillingCommand{
			plan: plan,
			apply: func(ctx context.Context, ledger *suitebilling.Store) error {
				_, err := ledger.ApplyAdjustment(ctx, *plan, operator)
				return err
			},
			preview: func(ctx context.Context, ledger *suitebilling.Store) (any, error) {
				return ledger.PreviewAdjustment(ctx, *plan, operator)
			},
		}, nil
	default:
		return suiteBillingCommand{}, errors.New("未知套件核算命令，请查看 teda suite-billing help")
	}
}

func runSuiteBilling(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(out, suiteBillingHelp)
		return err
	}
	action := args[0]
	fs := flag.NewFlagSet("suite-billing "+action, flag.ContinueOnError)
	fs.SetOutput(out)
	stateDir := fs.String("state-dir", os.Getenv(suitebilling.HostDirEnv), "宿主的私有状态目录")
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if action == "preview" || action == "call" {
		workspace := fs.String("workspace-id", "", "受信后台当前使用的工作区标识")
		invocation := ""
		if action == "call" {
			fs.StringVar(&invocation, "invocation-id", "", "原始业务调用编号")
		}
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || strings.TrimSpace(*workspace) == "" {
			return errors.New("查询需要 --workspace-id")
		}
		if action == "call" && strings.TrimSpace(invocation) == "" {
			return errors.New("查询原单需要 --invocation-id")
		}
		ledger, err := suitebilling.OpenHost(ctx, *stateDir, true)
		if err != nil {
			return err
		}
		defer ledger.Close()
		if action == "call" {
			detail, err := ledger.CallDetail(ctx, *workspace, invocation)
			if err != nil {
				return err
			}
			return enc.Encode(detail)
		}
		preview, err := ledger.Preview(ctx, *workspace)
		if err != nil {
			return err
		}
		return enc.Encode(preview)
	}

	workspace, operator := "", ""
	if action == "adjust" {
		fs.StringVar(&workspace, "workspace-id", "", "获准更正原单所属的工作区")
		account, err := user.Current()
		if err != nil {
			return fmt.Errorf("无法核实宿主操作者: %w", err)
		}
		operator = "uid:" + account.Uid
	}
	command, err := suiteBillingCommandFor(action, operator)
	if err != nil {
		return err
	}
	plan := fs.String("plan", "", "待核对的本机 JSON 授权计划")
	confirm := fs.String("confirm-sha256", "", "核对后批准的计划摘要")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 || *plan == "" {
		return errors.New("套件权益操作需要 --plan")
	}
	path, err := suitebilling.HostDirectory(*stateDir)
	if err != nil {
		return err
	}
	if err := readBillingPlan(*plan, command.plan); err != nil {
		return err
	}
	var preview any
	if adjustment, ok := command.plan.(*suitebilling.AdjustmentPlan); ok {
		if workspace == "" || workspace != adjustment.Workspace {
			return errors.New("更正需要与计划一致的 --workspace-id")
		}
		ledger, err := suitebilling.OpenHost(ctx, *stateDir, true)
		if err != nil {
			return err
		}
		preview, err = command.preview(ctx, ledger)
		_ = ledger.Close()
		if err != nil {
			return err
		}
	}
	payload, err := json.Marshal(struct {
		Action     string `json:"action"`
		Ledger     string `json:"ledger_directory"`
		Plan       any    `json:"plan"`
		Adjustment any    `json:"adjustment,omitempty"`
	}{action, path, command.plan, preview})
	if err != nil {
		return err
	}
	digest := suitebilling.Digest(payload)
	result := struct {
		Action     string `json:"action"`
		Ledger     string `json:"ledger_directory"`
		Digest     string `json:"confirm_sha256"`
		Plan       any    `json:"plan"`
		Applied    bool   `json:"applied"`
		Adjustment any    `json:"adjustment,omitempty"`
	}{Action: action, Ledger: path, Digest: digest, Plan: command.plan, Adjustment: preview}
	if *confirm == "" {
		return enc.Encode(result)
	}
	if *confirm != digest {
		return errors.New("确认摘要与当前计划或宿主账本不一致")
	}
	ledger, err := suitebilling.OpenHost(ctx, *stateDir, false)
	if err != nil {
		return err
	}
	defer ledger.Close()
	if err := command.apply(ctx, ledger); err != nil {
		return fmt.Errorf("套件权益更新失败: %w", err)
	}
	result.Applied = true
	return enc.Encode(result)
}

func readBillingPlan(path string, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	const maxBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return err
	}
	content := bytes.TrimSpace(data)
	if len(data) > maxBytes || len(content) == 0 || content[0] != '{' {
		return errors.New("套件授权计划须为不超过 64 KiB 的 JSON 对象")
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("套件授权计划只接受一个 JSON 对象")
	}
	return nil
}
