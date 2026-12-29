package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"time"

	"teda/internal/l2config"
	"teda/internal/verification"
)

func runImportCriterionReceipt(args []string, input io.Reader) error {
	flags := flag.NewFlagSet("criterion-receipt-import", flag.ContinueOnError)
	configPath := flags.String("config", "", "受信后台配置")
	projectRef := flags.String("workspace-ref", "", "登记工程")
	verifierRef := flags.String("verifier-ref", "", "登记分项验收器")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || *projectRef == "" || *verifierRef == "" || flags.NArg() > 0 {
		return errors.New("用法：teda-backend criterion-receipt-import --config PATH --workspace-ref REF --verifier-ref REF < RECEIPT.json")
	}
	cfg, err := l2config.Load(*configPath)
	if err != nil {
		return err
	}
	for _, workspace := range cfg.Workspaces {
		if workspace.Ref != *projectRef {
			continue
		}
		for _, verifier := range workspace.EvidenceVerifiers {
			if verifier.Ref != *verifierRef {
				continue
			}
			raw, err := io.ReadAll(io.LimitReader(input, (16<<10)+1))
			if err != nil {
				return errors.New("读取已签名独立回执失败")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := verification.ImportCriterionReceipt(ctx, verifier, workspace.Ref, raw, time.Now()); err != nil {
				return errors.New("拒绝导入独立回执，请核对签名、工程、范围、有效期及回执顺序")
			}
			return nil
		}
	}
	return errors.New("当前工程未登记指定分项验收器")
}
