package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"teda/internal/backend"
	"teda/internal/suitebilling"
)

func prepareBackendSuiteBilling(ctx context.Context, cfg backend.Config, stateDir string) (*suitebilling.Store, string, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, "", nil
	}
	dir, err := suitebilling.HostDirectory(stateDir)
	if err != nil {
		return nil, "", err
	}
	roots := append([]string{cfg.Workspace}, cfg.ReadRoots...)
	roots = append(roots, cfg.SkillRoots...)
	roots = append(roots, cfg.AllowFiles...)
	if cfg.Tasks != nil {
		for _, verifier := range cfg.Tasks.Verifiers {
			roots = append(roots, verifier.Profile.ReadRoot)
		}
		for _, project := range cfg.Tasks.Workspaces {
			roots = append(roots, project.Root)
			for _, ref := range project.ReadOnly {
				roots = append(roots, ref.Path)
			}
		}
	}
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, "", err
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, "", err
		}
		if suiteBillingPathWithin(real, dir) || suiteBillingPathWithin(dir, real) {
			return nil, "", errors.New("套件账本必须位于宿主私有目录，且在工程和只读来源之外")
		}
	}
	ledger, err := suitebilling.OpenHost(ctx, stateDir, false)
	if err != nil {
		return nil, "", err
	}
	return ledger, dir, nil
}

func suiteBillingPathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
