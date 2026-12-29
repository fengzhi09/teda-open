// Package viewperm 保存本机协作只读视图的查看许可。许可由宿主进程在本机用户明确确认后写入受管私有目录，
// 后台在每次只读查看前核对。它只授权本机只读查看，与执行授权、宿主 collab.json 和互联网权限相互独立，不含凭据。
package viewperm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/collab/fileowner"
)

const (
	// FileName 是查看许可在受管私有目录中的文件名。
	FileName = "collab-view.json"
	// TTL 是一次明确确认后查看许可的有效期。
	TTL = 24 * time.Hour
	// MaxBytes 是许可文件的字节上限。
	MaxBytes = 4 << 10

	version = 1
)

var (
	// ErrNotExist 表示尚无查看许可。
	ErrNotExist = errors.New("viewperm: 尚无查看许可")
	// ErrUnsafe 表示许可文件或其所在目录不是当前用户所有的 0600 普通文件或 0700 真实目录。
	ErrUnsafe = errors.New("viewperm: 查看许可文件或目录不受信")
	// ErrInvalid 表示许可内容缺失、含未知字段或取值不自洽。
	ErrInvalid = errors.New("viewperm: 查看许可内容无效")
	// ErrWrite 表示许可未能原子写入；已有许可保持不变。
	ErrWrite = errors.New("viewperm: 无法写入查看许可")
)

// Record 是一条查看许可。它绑定归一后的登记身份（工作空间、工程 ref、后台配置修订）和可选的原任务修订，
// 带独立的查看代次与有效期；登记身份或任务换版后，旧许可不能复用。
type Record struct {
	Version        int       `json:"version"`
	WorkspaceID    string    `json:"workspace_id"`
	ProjectRef     string    `json:"project_ref"`
	ConfigRevision string    `json:"config_revision"`
	Generation     uint64    `json:"generation"`
	GrantedAt      time.Time `json:"granted_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	TaskID         string    `json:"task_id,omitempty"`
	TaskRevision   uint64    `json:"task_revision,omitempty"`
}

// Next 基于当前许可构造本次本机确认后的新许可：代次严格递增，版本与有效期字段由本包统一维护。
// current 为 nil 表示首次开启，代次从 1 起；绑定身份与任务修订必须满足 Record 的自洽约束。
func Next(current *Record, workspaceID, projectRef, configRevision, taskID string, taskRevision uint64, now, notAfter time.Time) (Record, error) {
	var generation uint64 = 1
	if current != nil {
		if current.Generation == ^uint64(0) {
			return Record{}, ErrInvalid
		}
		generation = current.Generation + 1
	}
	expires := now.Add(TTL)
	if !notAfter.IsZero() && notAfter.Before(expires) {
		expires = notAfter
	}
	rec := Record{
		Version: version, WorkspaceID: workspaceID, ProjectRef: projectRef, ConfigRevision: configRevision,
		Generation: generation, GrantedAt: now, ExpiresAt: expires,
		TaskID: taskID, TaskRevision: taskRevision,
	}
	if err := rec.validate(); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Bound 报告 rec 是否精确绑定给定的登记身份与任务；taskID 为空表示未绑定任务的视图。
func (r Record) Bound(workspaceID, projectRef, configRevision, taskID string, taskRevision uint64) bool {
	return r.WorkspaceID == workspaceID && r.ProjectRef == projectRef && r.ConfigRevision == configRevision &&
		r.TaskID == taskID && r.TaskRevision == taskRevision
}

func (r Record) validate() error {
	switch {
	case r.Version != version, strings.TrimSpace(r.WorkspaceID) == "", strings.TrimSpace(r.ProjectRef) == "",
		strings.TrimSpace(r.ConfigRevision) == "", r.Generation == 0, r.GrantedAt.IsZero(), !r.ExpiresAt.After(r.GrantedAt):
		return ErrInvalid
	case (r.TaskID == "") != (r.TaskRevision == 0):
		return ErrInvalid
	}
	return nil
}

// Load 严格读取 dir 中的查看许可：dir 须为当前用户所有的 0700 真实目录，文件须为当前用户所有的 0600 普通文件，
// 内容不得含未知字段或尾随数据。文件不存在时返回 ErrNotExist；不受信或内容无效时返回 ErrUnsafe 或 ErrInvalid，
// 调用方不得把这两种失败当作“尚未开启”放行。
func Load(dir string) (Record, error) {
	var rec Record
	if !privateDir(dir) {
		return rec, ErrUnsafe
	}
	path := filepath.Join(dir, FileName)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return rec, ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileowner.Current(info) {
		return rec, ErrUnsafe
	}
	file, err := os.Open(path)
	if err != nil {
		return rec, ErrUnsafe
	}
	defer file.Close()
	// 打开后核对句柄仍指向刚才检查过的文件，避免检查与打开之间文件被替换。
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return rec, ErrUnsafe
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaxBytes+1))
	if err != nil || len(raw) > MaxBytes {
		return rec, ErrInvalid
	}
	if hasDuplicatePermitField(raw) {
		return rec, ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return rec, ErrInvalid
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return rec, ErrInvalid
	}
	return rec, rec.validate()
}

// hasDuplicatePermitField 检查许可 JSON 顶层是否存在大小写或 Unicode 折叠等价的重复键。
// encoding/json 会把这类键匹配到同一字段并采用后出现的值；这里只用 strings.EqualFold 比较已见键，
// 不另设键名白名单或拒绝无歧义的大小写变体，其余结构与字段仍由下方严格解码校验。
func hasDuplicatePermitField(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return false
	}
	var seen []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := keyTok.(string)
		if !ok {
			return false
		}
		for _, prior := range seen {
			if strings.EqualFold(key, prior) {
				return true
			}
		}
		seen = append(seen, key)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return false
		}
	}
	return false
}

// Save 以原子方式把 rec 写为 dir 中的查看许可：先写同目录下的私有临时文件再重命名，最终文件为 0600。
// 任一步失败都返回 ErrWrite，不留下半成品，已有许可保持不变。
func Save(dir string, rec Record) error {
	if err := rec.validate(); err != nil {
		return err
	}
	if !privateDir(dir) {
		return ErrUnsafe
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return ErrInvalid
	}
	tmp, err := os.CreateTemp(dir, ".collab-view-*.tmp")
	if err != nil {
		return ErrWrite
	}
	defer os.Remove(tmp.Name())
	for _, step := range []func() error{
		func() error { return tmp.Chmod(0o600) },
		func() error { _, err := tmp.Write(raw); return err },
		tmp.Sync,
		func() error { return tmp.Close() },
		func() error { return os.Rename(tmp.Name(), filepath.Join(dir, FileName)) },
	} {
		if err := step(); err != nil {
			return ErrWrite
		}
	}
	return nil
}

// privateDir 报告 dir 是当前用户所有的 0700 真实目录。
func privateDir(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm() == 0o700 && fileowner.Current(info)
}
