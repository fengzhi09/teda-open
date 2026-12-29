package ledger

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testSpace = "space-alpha"

// ledgerDir 返回尚不存在的账本目录，它的父目录是本测试进程的私有临时目录。
func ledgerDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	// TempDir 的权限随 umask 变化，显式收紧为 0700 才满足 Open 的父路径检查。
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "ledger")
}

func open(t *testing.T, dir, space string) *Store {
	t.Helper()
	s, err := Open(dir, space)
	if err != nil {
		t.Fatalf("Open(%s, %q): %v", dir, space, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// bump 返回把快照里的 n 加上 step 的 change。
func bump(step int) func(json.RawMessage) (json.RawMessage, error) {
	return func(cur json.RawMessage) (json.RawMessage, error) {
		var state struct {
			N int `json:"n"`
		}
		if err := json.Unmarshal(cur, &state); err != nil {
			return nil, err
		}
		state.N += step
		return json.Marshal(state)
	}
}

// count 经 View 读取快照里的 n。
func count(t *testing.T, s *Store) int {
	t.Helper()
	doc, err := s.View(context.Background())
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	var state struct {
		N int `json:"n"`
	}
	if err := json.Unmarshal(doc, &state); err != nil {
		t.Fatalf("View 返回 %s: %v", doc, err)
	}
	return state.N
}

// padded 返回恰好 size 字节的合法 JSON 对象。
func padded(size int) json.RawMessage {
	const frame = `{"pad":""}`
	return json.RawMessage(`{"pad":"` + strings.Repeat("x", size-len(frame)) + `"}`)
}

func dbPath(dir string) string { return filepath.Join(dir, dbName) }

func requireErr(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: 错误 = %v，期望 %v", what, err, want)
	}
}

// execRaw 绕过 Open 直接对数据库文件执行语句，用来制造损坏或旧格式的账本。
func execRaw(t *testing.T, dir string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

// 失败的 Update 不改变已提交的快照：另一条连接读到的仍是原值，之后账本照常可写。
func TestUpdateFailureKeepsCommittedState(t *testing.T) {
	ctx := context.Background()
	dir := ledgerDir(t)
	writer := open(t, dir, testSpace)
	peer := open(t, dir, testSpace)
	if err := writer.Update(ctx, bump(1)); err != nil {
		t.Fatal(err)
	}

	boom := errors.New("boom")
	canceled, cancel := context.WithCancel(ctx)
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		change func(json.RawMessage) (json.RawMessage, error)
		want   error
	}{
		{"回调返回错误", ctx, func(json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"n":100}`), boom
		}, boom},
		{"回调内取消", canceled, func(json.RawMessage) (json.RawMessage, error) {
			cancel()
			return json.RawMessage(`{"n":100}`), nil
		}, context.Canceled},
		{"快照不是对象", ctx, func(json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`[100]`), nil
		}, ErrInvalid},
		{"快照超过上限", ctx, func(json.RawMessage) (json.RawMessage, error) {
			return padded(MaxStateBytes + 1), nil
		}, ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireErr(t, writer.Update(tc.ctx, tc.change), tc.want, "Update")
			if got := count(t, peer); got != 1 {
				t.Fatalf("失败后 n = %d，期望 1", got)
			}
		})
	}

	if err := writer.Update(ctx, bump(1)); err != nil {
		t.Fatalf("多次失败后仍应可写: %v", err)
	}
	if got := count(t, peer); got != 2 {
		t.Fatalf("n = %d，期望 2", got)
	}
}

// 目录只绑定一个空间：其他空间打不开，被拒绝的打开也不改写绑定和快照。
func TestOpenRejectsOtherSpace(t *testing.T) {
	dir := ledgerDir(t)
	s := open(t, dir, testSpace)
	if err := s.Update(context.Background(), bump(2)); err != nil {
		t.Fatal(err)
	}
	_, err := Open(dir, "space-beta")
	requireErr(t, err, ErrSpaceMismatch, "Open")
	if got := count(t, open(t, dir, testSpace)); got != 2 {
		t.Fatalf("n = %d，期望 2", got)
	}
}

// 损坏的账本重开被拒绝，换成其他空间也不能借机重绑或修复。
func TestOpenRejectsCorruptLedger(t *testing.T) {
	for _, tc := range []struct {
		name, damage    string
		want, wantOther error
	}{
		{"快照损坏", `UPDATE ledger SET doc='{"n":'`, ErrCorrupt, ErrSpaceMismatch},
		{"记录缺失", `DELETE FROM ledger`, ErrCorrupt, ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := ledgerDir(t)
			s := open(t, dir, testSpace)
			if err := s.Update(context.Background(), bump(1)); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			execRaw(t, dir, tc.damage)

			_, err := Open(dir, testSpace)
			requireErr(t, err, tc.want, "重开")
			_, err = Open(dir, "space-beta")
			requireErr(t, err, tc.wantOther, "其他空间重开")
			// 其他空间被拒绝之后，账本既没有被重绑，也没有被修复。
			_, err = Open(dir, testSpace)
			requireErr(t, err, tc.want, "再次重开")
		})
	}
}

// 没有表但头部标记不为 0 的空库属于其他格式，不能被当作新账本初始化。
func TestOpenRejectsEmptyUnsupportedFormat(t *testing.T) {
	dir := ledgerDir(t)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	execRaw(t, dir, `PRAGMA user_version = 7`)
	_, err := Open(dir, testSpace)
	requireErr(t, err, ErrFormat, "Open")
}

// 每个进程各自打开一个 Store，即各自一条连接。两个进程同时写入，所有更新都要保留。
func TestUpdateSerializesAcrossProcesses(t *testing.T) {
	const each = 40
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := ledgerDir(t)
	reader := open(t, dir, testSpace)

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, self, "-test.run=^TestLedgerChildWriter$", "--")
	child.Env = append(os.Environ(),
		"TEDA_LEDGER_CHILD=1",
		"TEDA_LEDGER_CHILD_DIR="+dir,
		"TEDA_LEDGER_CHILD_SPACE="+testSpace,
		"TEDA_LEDGER_CHILD_EACH="+strconv.Itoa(each),
	)
	var output bytes.Buffer
	child.Stdout = &output
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("启动子进程: %v", err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	// 子进程打开自己的连接后在 stderr 报告就绪，两个进程随后同时开始写入。
	if line, err := bufio.NewReader(stderr).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("子进程未就绪: 读到 %q, %v", line, err)
	}
	parentErr := make(chan error, 1)
	go func() {
		if _, err := io.WriteString(stdin, "go\n"); err != nil {
			parentErr <- err
			return
		}
		for n := 0; n < each; n++ {
			if err := reader.Update(ctx, bump(1)); err != nil {
				parentErr <- err
				return
			}
		}
		parentErr <- nil
	}()
	_, _ = io.Copy(io.Discard, stderr)
	if err := child.Wait(); err != nil {
		t.Fatalf("子进程: %v\n%s", err, output.String())
	}
	if err := <-parentErr; err != nil {
		t.Fatalf("父进程: %v\n%s", err, output.String())
	}
	if got, want := count(t, reader), 2*each; got != want {
		t.Fatalf("n = %d，期望 %d：两个进程的写入没有全部保留", got, want)
	}
}

// TestLedgerChildWriter 只在 TestUpdateSerializesAcrossProcesses 启动的子进程里运行：
// 打开自己的连接后在 stderr 报告就绪，收到父进程的 go\n 握手后才开始写入。
func TestLedgerChildWriter(t *testing.T) {
	if os.Getenv("TEDA_LEDGER_CHILD") != "1" {
		t.Skip("只在子进程里运行")
	}
	each, err := strconv.Atoi(os.Getenv("TEDA_LEDGER_CHILD_EACH"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(os.Getenv("TEDA_LEDGER_CHILD_DIR"), os.Getenv("TEDA_LEDGER_CHILD_SPACE"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fmt.Fprintln(os.Stderr, "ready")
	if line, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil || line != "go\n" {
		t.Fatalf("未收到父进程的 go 握手: 读到 %q, %v", line, err)
	}
	for n := 0; n < each; n++ {
		if err := s.Update(context.Background(), bump(1)); err != nil {
			t.Fatal(err)
		}
	}
}

// 子进程在写事务里写入未提交的快照后被终止。重启后只读回原确认的快照，未提交的状态不出现，账本仍可写。
func TestCrashDuringWriteTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := ledgerDir(t)
	first := open(t, dir, testSpace)
	if err := first.Update(ctx, bump(1)); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, self, "-test.run=^TestLedgerChildCrash$", "--")
	child.Env = append(os.Environ(),
		"TEDA_LEDGER_CRASH_CHILD=1",
		"TEDA_LEDGER_CRASH_DIR="+dir,
		"TEDA_LEDGER_CRASH_SPACE="+testSpace,
	)
	var output bytes.Buffer
	child.Stdout = &output
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("启动子进程: %v", err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	// 子进程报告它已在写事务里写入 {"n":2}，此时终止它。
	if line, err := bufio.NewReader(stderr).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("子进程未就绪: 读到 %q, %v\n%s", line, err, output.String())
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatalf("子进程在终止前已退出: %v\n%s", err, output.String())
	}
	if err := child.Wait(); err == nil {
		t.Fatalf("子进程应被终止，而不是自行退出\n%s", output.String())
	}

	// 重启证据只用公开 API。
	restarted := open(t, dir, testSpace)
	if got := count(t, restarted); got != 1 {
		t.Fatalf("崩溃后 n = %d，期望读回原确认的 1", got)
	}
	if err := restarted.Update(ctx, bump(1)); err != nil {
		t.Fatalf("崩溃后仍应可写: %v", err)
	}
	if got := count(t, restarted); got != 2 {
		t.Fatalf("崩溃后重新写入 n = %d，期望 2", got)
	}
}

// TestLedgerChildCrash 只在 TestCrashDuringWriteTransaction 启动的子进程里运行：
// 在写事务里写入未提交的快照 {"n":2} 后停住，直到被父进程终止。
func TestLedgerChildCrash(t *testing.T) {
	if os.Getenv("TEDA_LEDGER_CRASH_CHILD") != "1" {
		t.Skip("只在子进程里运行")
	}
	s, err := Open(os.Getenv("TEDA_LEDGER_CRASH_DIR"), os.Getenv("TEDA_LEDGER_CRASH_SPACE"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE ledger SET doc=? WHERE id=1`, []byte(`{"n":2}`)); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stderr, "ready")
	time.Sleep(time.Hour)
}
