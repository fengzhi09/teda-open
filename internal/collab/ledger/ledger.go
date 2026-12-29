// Package ledger 按空间保存一份协作账本快照。快照是一个 JSON 对象，存放在宿主指定的私有目录里，
// 每个目录只绑定一个空间。修改在 SQLite 写事务内读取最新快照、调用一次 change 后提交，失败即回滚。
// 授权、凭据和编号去重不属于本包，由调用者在 change 内核对。
package ledger

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/collab/fileowner"

	_ "modernc.org/sqlite"
)

// MaxStateBytes 是单个快照的字节上限，读取和写入都按它检查。
const MaxStateBytes = 1 << 20

// dbName 是目录内的数据库文件名。applicationID 与 formatVersion 写在数据库头部，用来识别账本归属和格式版本。
// busyTimeout 是等待其他连接释放写锁的上限。
const (
	dbName        = "ledger.sqlite"
	applicationID = 0x54454C44
	formatVersion = 1
	busyTimeout   = 5 * time.Second
)

var (
	// ErrInvalid 表示 space 为空、dir 不是绝对路径、change 为 nil，或快照不是 JSON 对象。
	ErrInvalid = errors.New("ledger: 参数或快照无效")
	// ErrUnsafeDir 表示 dir 或数据库文件不是有效用户所有的私有真实目录（0700）或普通文件（0600），
	// 或父路径不可信：所有者不是有效用户或 root、可被组或其他用户写入、含不可信的符号链接。
	ErrUnsafeDir = errors.New("ledger: 状态目录或文件不安全")
	// ErrSpaceMismatch 表示目录已绑定另一个空间。
	ErrSpaceMismatch = errors.New("ledger: 目录已绑定其他空间")
	// ErrFormat 表示数据库不是当前格式的账本。
	ErrFormat = errors.New("ledger: 不支持的账本格式")
	// ErrCorrupt 表示已保存的快照不是 JSON 对象，或账本记录缺失。
	ErrCorrupt = errors.New("ledger: 账本状态损坏")
	// ErrTooLarge 表示快照超过 MaxStateBytes。
	ErrTooLarge = errors.New("ledger: 快照超过容量上限")
	// ErrNotExist 表示 ReadExisting 找不到现存账本；调用方应如实报告“未观测”，不得据此新建。
	ErrNotExist = errors.New("ledger: 账本不存在")
	// ErrReadOnly 表示对只读账本调用了 Update。
	ErrReadOnly = errors.New("ledger: 账本以只读方式打开")
)

// Store 是一个空间在一个私有目录上的账本。Store 可以被多个 goroutine 共用。
// 同一目录也可以被多个 Store 或多个进程同时打开，写入由 SQLite 写事务串行化。
type Store struct {
	db       *sql.DB
	space    string
	readOnly bool
}

// Open 打开或新建 dir 中的账本，并把 dir 绑定到 space。dir 须为绝对路径，指向有效用户所有的私有真实目录（0700），
// 不存在时按 0700 创建；各级父目录须由有效用户或 root 所有，且不可被组或其他用户写入，root 所有的 sticky 目录（如 /tmp）除外。
// dir 自身和数据库文件不可以是符号链接，位于仅所有者可写目录内的符号链接（如 macOS 的 /var）按目标解析。
// 不满足时返回 ErrUnsafeDir，Open 不代为修改已有路径的权限。
// 同一目录用其他 space 打开时返回 ErrSpaceMismatch；账本损坏或格式不符时返回 ErrCorrupt 或 ErrFormat，Open 不修复、不重建。
func Open(dir, space string) (*Store, error) {
	if strings.TrimSpace(space) == "" || !filepath.IsAbs(dir) {
		return nil, ErrInvalid
	}
	dir, err := prepareDir(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, dbName)
	if err := prepareFile(path); err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: fmt.Sprintf("_pragma=busy_timeout(%d)&_txlock=immediate", busyTimeout.Milliseconds())}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, space: space}
	if err := s.bind(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// ReadExisting 以只读方式打开 dir 中的现存账本，供只读投影使用：不创建目录、文件或表，也不修改任何记录，
// 之后调用 Update 返回 ErrReadOnly。dir 或数据库文件不存在时返回 ErrNotExist。
// 其余检查与 Open 一致：目录与文件须为当前用户私有（ErrUnsafeDir），格式、空间绑定与记录须有效
// （ErrFormat、ErrSpaceMismatch、ErrCorrupt）；不满足时如实失败，不修复、不重建。
func ReadExisting(dir, space string) (*Store, error) {
	if strings.TrimSpace(space) == "" || !filepath.IsAbs(dir) {
		return nil, ErrInvalid
	}
	resolved, err := resolveDir(filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(resolved)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm() != 0o700 || !fileowner.Current(info) {
		return nil, fmt.Errorf("%w: %s 须是有效用户所有的私有真实目录", ErrUnsafeDir, dir)
	}
	path := filepath.Join(resolved, dbName)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotExist
	}
	if err := checkPrivate(path); err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: fmt.Sprintf("_pragma=busy_timeout(%d)&mode=ro", busyTimeout.Milliseconds())}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, space: space, readOnly: true}
	if err := s.verifyFormat(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.bind(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// verifyFormat 核对现存数据库是当前格式的账本。空白库或头部标记不符一律返回 ErrFormat，只读入口不建表。
func (s *Store) verifyFormat() error {
	var app, ver int
	if err := s.db.QueryRow(`PRAGMA application_id`).Scan(&app); err != nil {
		return err
	}
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		return err
	}
	if app != applicationID || ver != formatVersion {
		return ErrFormat
	}
	return nil
}

// Close 释放连接，已提交的快照不受影响。之后的 View 或 Update 返回错误，重复调用 Close 无害。
func (s *Store) Close() error { return s.db.Close() }

// View 返回当前已提交的快照。新账本的快照是空对象 {}。
func (s *Store) View(ctx context.Context) (json.RawMessage, error) {
	return s.read(ctx, s.db)
}

// Update 在写事务内读取最新快照，交给 change 计算一次新快照后提交。change 执行期间持有账本写锁，
// 只应做内存计算。change 返回错误、新快照不是 JSON 对象、超过 MaxStateBytes、ctx 结束或提交失败时，
// 事务回滚，已提交的快照保持不变。Update 返回 nil 表示新快照已持久化。
func (s *Store) Update(ctx context.Context, change func(json.RawMessage) (json.RawMessage, error)) error {
	if change == nil {
		return ErrInvalid
	}
	if s.readOnly {
		return ErrReadOnly
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := s.read(ctx, tx)
	if err != nil {
		return err
	}
	next, err := change(current)
	if err != nil {
		return fmt.Errorf("ledger: change: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isObject(next) {
		return ErrInvalid
	}
	if len(next) > MaxStateBytes {
		return ErrTooLarge
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ledger SET doc=? WHERE id=1`, []byte(next)); err != nil {
		return err
	}
	return tx.Commit()
}

// read 读取快照，并确认账本仍绑定当前空间。
func (s *Store) read(ctx context.Context, q querier) (json.RawMessage, error) {
	var space string
	var doc []byte
	err := q.QueryRowContext(ctx, `SELECT space, doc FROM ledger WHERE id=1`).Scan(&space, &doc)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrCorrupt
	case err != nil:
		return nil, err
	case space != s.space:
		return nil, ErrSpaceMismatch
	case len(doc) > MaxStateBytes:
		return nil, ErrTooLarge
	case !isObject(doc):
		return nil, ErrCorrupt
	}
	return json.RawMessage(doc), nil
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func isObject(doc []byte) bool {
	trimmed := bytes.TrimSpace(doc)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(doc)
}

// bind 在写事务内把目录绑定到 space。只有空白的新库才建立表和绑定行；已有的账本经 read 原样核对，
// 记录缺失或快照损坏返回 ErrCorrupt，绑定到其他空间返回 ErrSpaceMismatch，两种情况都不改写账本。
func (s *Store) bind() error {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	known, err := initFormat(tx)
	if err != nil {
		return err
	}
	if !known {
		if _, err := tx.Exec(`INSERT INTO ledger(id, space, doc) VALUES(1, ?, '{}')`, s.space); err != nil {
			return err
		}
	}
	if _, err := s.read(context.Background(), tx); err != nil {
		return err
	}
	return tx.Commit()
}

// initFormat 报告数据库是否已是当前格式的账本。只有 application_id 和 user_version 都为 0 且没有任何表的空白新库
// 才被初始化为当前格式，其余返回 ErrFormat，包括没有表但头部标记不为 0 的数据库。
func initFormat(tx *sql.Tx) (known bool, err error) {
	var app, ver int
	if err := tx.QueryRow(`PRAGMA application_id`).Scan(&app); err != nil {
		return false, err
	}
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		return false, err
	}
	if app == applicationID && ver == formatVersion {
		return true, nil
	}
	var tables int
	if err := tx.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&tables); err != nil {
		return false, err
	}
	if app != 0 || ver != 0 || tables != 0 {
		return false, ErrFormat
	}
	for _, stmt := range []string{
		`CREATE TABLE ledger (id INTEGER PRIMARY KEY CHECK(id=1), space TEXT NOT NULL, doc BLOB NOT NULL)`,
		fmt.Sprintf(`PRAGMA application_id = %d`, applicationID),
		fmt.Sprintf(`PRAGMA user_version = %d`, formatVersion),
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return false, err
		}
	}
	return false, nil
}

// prepareDir 确认 dir 是有效用户所有的私有真实目录，不存在时按 0700 创建，不改动已有目录的权限。
// 返回不含符号链接的规范化路径，数据库文件按它检查和打开。
func prepareDir(dir string) (string, error) {
	resolved, err := resolveDir(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(resolved, 0o700); err != nil {
		return "", err
	}
	// 新建的中间目录同样要过父路径检查。
	if resolved, err = resolveDir(resolved); err != nil {
		return "", err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}
	if info.Mode().Perm() != 0o700 || !fileowner.Current(info) {
		return "", fmt.Errorf("%w: %s 须是有效用户所有的私有真实目录", ErrUnsafeDir, dir)
	}
	return resolved, nil
}

// resolveDir 从根开始逐级核对 dir 的父路径，返回不含符号链接的规范化路径。每一级须是由有效用户或 root 所有的真实目录，
// 且不可被组或其他用户写入，仅同组可写的目录同样拒绝，只有 root 所有的 sticky 目录（如 /tmp）例外。
// 符号链接只有位于仅所有者可写的目录内时（如 macOS 的 /var）才按目标解析并从根重新核对，其余一律拒绝，dir 自身也不例外。
// 尚不存在的中间目录由调用者创建后再核对一次。
func resolveDir(dir string) (string, error) {
	const root = string(filepath.Separator)
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	resolved, parent := root, rootInfo
	rest := strings.Split(dir, root)
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		if name == "" {
			continue
		}
		path := filepath.Join(resolved, name)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// 其后各级都尚不存在，交给调用者创建。
			return filepath.Join(append([]string{path}, rest...)...), nil
		case err != nil:
			return "", fmt.Errorf("%w: %s: %v", ErrUnsafeDir, path, err)
		case info.Mode()&os.ModeSymlink != 0:
			if len(rest) == 0 || parent.Mode().Perm()&0o022 != 0 {
				return "", fmt.Errorf("%w: %s 是符号链接", ErrUnsafeDir, path)
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				return "", fmt.Errorf("%w: %s: %v", ErrUnsafeDir, path, err)
			}
			rest = append(strings.Split(target, root), rest...)
			resolved, parent = root, rootInfo
			continue
		case !info.Mode().IsDir():
			return "", fmt.Errorf("%w: %s 不是目录", ErrUnsafeDir, path)
		}
		if err := checkAncestor(path, info); err != nil {
			return "", err
		}
		resolved, parent = path, info
	}
	return resolved, nil
}

// checkAncestor 要求祖先目录由有效用户或 root 所有，且不可被组或其他用户写入。可写的目录只有 root 所有的 sticky 目录可以接受。
func checkAncestor(path string, info fs.FileInfo) error {
	root := fileowner.Root(info)
	switch {
	case !root && !fileowner.Current(info):
		return fmt.Errorf("%w: %s 属于其他用户", ErrUnsafeDir, path)
	case info.Mode().Perm()&0o022 != 0 && (!root || info.Mode()&os.ModeSticky == 0):
		return fmt.Errorf("%w: %s 可被组或其他用户写入", ErrUnsafeDir, path)
	}
	return nil
}

// prepareFile 以 0600 建立数据库文件，并确认数据库及其边文件都是当前用户私有的普通文件。
func prepareFile(path string) error {
	for _, name := range []string{path + "-journal", path + "-wal", path + "-shm"} {
		if err := checkPrivate(name); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		// 另一个进程可能恰好先建立文件，此时沿用已存在的文件。
		if err := createPrivate(path); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return checkPrivate(path)
}

func createPrivate(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

// checkPrivate 要求 name 不存在，或是有效用户所有的私有普通文件（0600）。符号链接不算普通文件。
func checkPrivate(name string) error {
	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !fileowner.Current(info) {
		return fmt.Errorf("%w: %s 须是当前用户所有的私有普通文件", ErrUnsafeDir, name)
	}
	return nil
}
