package feedback

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var (
	ErrNotReady      = errors.New("feedback: receipt database has not been created")
	ErrSourceChanged = errors.New("feedback: observation source changed")
	ErrWindow        = errors.New("feedback: invalid receipt range")
)

type HostWindow struct {
	Binding    string
	Receipts   []Receipt
	NextSeq    uint64
	ThroughSeq uint64
	HasMore    bool
}

// PageHostWindow 重查宿主读取授权并按固定水位读页。limit 为零时只读绑定和水位。
func PageHostWindow(ctx context.Context, identity HostIdentity, binding string, after uint64, through *uint64, limit int) (HostWindow, error) {
	var out HostWindow
	if limit < 0 || limit > 1000 || (limit == 0 || binding == "") && (after != 0 || through != nil) {
		return out, ErrWindow
	}
	config := os.Getenv(HostConfigEnv)
	reg, source, dir, err := observationGrant(ctx, config, identity)
	if err != nil {
		return out, err
	}
	if binding != "" && binding != source {
		return out, ErrSourceChanged
	}
	authorize := func(ctx context.Context, _ Scope, action Action) error {
		if action != Read {
			return ErrDenied
		}
		if os.Getenv(HostConfigEnv) != config {
			return ErrSourceChanged
		}
		_, current, _, err := observationGrant(ctx, config, identity)
		if err != nil {
			return err
		}
		if current != source {
			return ErrSourceChanged
		}
		return nil
	}
	scope := reg.binding().Scope
	store, err := Open(ctx, Config{PrivateDir: dir, Scope: scope, Authorize: authorize})
	if err != nil {
		return out, err
	}
	defer store.Close()
	out, err = store.readWindow(ctx, after, through, limit)
	if err != nil {
		return HostWindow{}, err
	}
	if err := authorize(ctx, scope, Read); err != nil {
		return HostWindow{}, err
	}
	out.Binding = source
	return out, nil
}

func observationGrant(ctx context.Context, path string, identity HostIdentity) (hostRegistration, string, string, error) {
	var configRevision string
	reg, _, err := resolveHost(ctx, path, identity, "", func(ctx context.Context, path string, info os.FileInfo, regs []hostRegistration) (map[string]bool, error) {
		if info != nil {
			configRevision = fmt.Sprintf("%s:%d", feedbackFileIdentity(info), info.ModTime().UnixNano())
		}
		return viewGrants(ctx, path, info, regs)
	})
	if err != nil {
		return reg, "", "", err
	}
	if !reg.Read || identity.WorkspaceID == "" || identity.ProjectID == "" || identity.ProjectRoot == "" {
		return reg, "", "", ErrDenied
	}
	key := grantKey(path, reg)
	dir := filepath.Join(filepath.Dir(path), "feedback-"+key)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return reg, "", "", ErrNotReady
	} else if err != nil || privateDirectory(dir) != nil {
		return reg, "", "", ErrInvalid
	}
	file := filepath.Join(dir, "feedback.sqlite")
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return reg, "", "", ErrNotReady
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !exclusiveOwner(info) {
		return reg, "", "", ErrInvalid
	}
	// 反馈写入使用 SQLite 回滚日志。拒绝依赖共享内存写入的 WAL 库。
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(file + suffix); !errors.Is(err, os.ErrNotExist) {
			return reg, "", "", ErrInvalid
		}
	}
	raw, _ := json.Marshal([]string{"teda.feedback.observation.v1", key, configRevision, feedbackFileIdentity(info)})
	return reg, key + fmt.Sprintf("%x", sha256.Sum256(raw)), dir, nil
}

func (s *Store) readWindow(ctx context.Context, after uint64, fixed *uint64, limit int) (HostWindow, error) {
	var high uint64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM receipts").Scan(&high); err != nil {
		return HostWindow{}, err
	}
	if limit == 0 {
		return HostWindow{NextSeq: high, ThroughSeq: high}, nil
	}
	through := high
	if fixed != nil {
		through = *fixed
	}
	if after > through || through > high {
		return HostWindow{}, ErrWindow
	}
	rows, err := s.db.QueryContext(ctx, "SELECT seq,payload FROM receipts WHERE seq>? AND seq<=? ORDER BY seq LIMIT ?", after, through, limit+1)
	if err != nil {
		return HostWindow{}, err
	}
	receipts, err := readRows(rows)
	if err != nil {
		return HostWindow{}, err
	}
	out := HostWindow{Receipts: receipts, NextSeq: through, ThroughSeq: through}
	if len(receipts) > limit {
		out.Receipts, out.HasMore = receipts[:limit:limit], true
		out.NextSeq = uint64(out.Receipts[limit-1].Sequence)
	}
	for _, row := range out.Receipts {
		if err := row.Fact.validate(); err != nil {
			return HostWindow{}, err
		}
	}
	return out, nil
}
