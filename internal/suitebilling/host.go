package suitebilling

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
)

const HostDirEnv = "TEDA_SUITE_BILLING_DIR"

// HostDirectory resolves the configured private state directory before the host checks workspace boundaries.
func HostDirectory(stateDir string) (string, error) {
	if !filepath.IsAbs(stateDir) {
		return "", errors.New("套件账本状态目录必须为绝对路径")
	}
	return canonicalHostPath(filepath.Join(stateDir, "suite-billing"))
}

func canonicalHostPath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return "", errors.New("套件账本状态路径包含失效符号链接")
	}
	parent, err := canonicalHostPath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

// OpenHost uses an owner-only ledger in the host configuration's private state directory.
// Read-only callers can inspect an existing ledger without provisioning its directory or schema.
func OpenHost(ctx context.Context, stateDir string, readOnly bool) (*Store, error) {
	dir, err := HostDirectory(stateDir)
	if err != nil {
		return nil, err
	}
	if !readOnly {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("套件账本目录仅限属主访问")
	}
	path := filepath.Join(dir, "ledger.db")
	info, err = os.Lstat(path)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("套件账本必须为仅属主访问的普通文件")
		}
	case readOnly || !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if !readOnly {
		return Open(ctx, path)
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Store{db: db, path: path}, nil
}
