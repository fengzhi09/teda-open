package sessioncatalog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

const (
	// maxLineBytes 限定子进程单行响应上限，避免异常输出把内存撑大。
	maxLineBytes = 4 << 20
	// closeGrace 是关闭连接后等待子进程自行退出的时间，超时则只杀这一个子进程。
	closeGrace = 2 * time.Second
)

// ErrMethodNotAllowed 表示请求的方法不在只读白名单内。
var ErrMethodNotAllowed = errors.New("方法不在只读白名单内")

// readOnlyMethods 是允许发送的全部协议方法。任何续接、恢复、执行历史任务的方法都不在此列。
var readOnlyMethods = map[string]bool{
	"initialize":   true,
	"initialized":  true,
	"thread/list":  true,
	"session/list": true,
}

// Conn 是一条只读 JSON-RPC 连接。
type Conn interface {
	Call(ctx context.Context, method string, params any, result any) error
	Notify(method string, params any) error
	Close() error
}

// Dialer 创建连接；测试用假实现替换真实子进程。
type Dialer func(ctx context.Context, command []string) (Conn, error)

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int   `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type procConn struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	scanner *bufio.Scanner

	mu     sync.Mutex
	nextID int
	closed bool
}

// DialProcess 以 stdio JSON-RPC 方式启动一个只读子进程。stderr 直接丢弃，不污染终端。
func DialProcess(ctx context.Context, command []string) (Conn, error) {
	if len(command) == 0 {
		return nil, errors.New("未指定命令")
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	return &procConn{cmd: cmd, stdin: stdin, scanner: scanner}, nil
}

func (c *procConn) write(req rpcRequest) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := c.stdin.Write(append(payload, '\n')); err != nil {
		return err
	}
	return nil
}

func (c *procConn) Call(ctx context.Context, method string, params any, result any) error {
	if !readOnlyMethods[method] {
		return fmt.Errorf("%w：%s", ErrMethodNotAllowed, method)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("连接已关闭")
	}
	c.nextID++
	id := c.nextID
	if err := c.write(rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		return fmt.Errorf("发送 %s 失败：%w", method, err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !c.scanner.Scan() {
			if err := c.scanner.Err(); err != nil {
				return fmt.Errorf("读取 %s 响应失败：%w", method, err)
			}
			return fmt.Errorf("%s 没有响应：子进程已退出", method)
		}
		line := bytes.TrimSpace(c.scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		if resp.ID == nil || *resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return fmt.Errorf("%s 返回错误：%s", method, resp.Error.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(resp.Result, result)
	}
}

func (c *procConn) Notify(method string, params any) error {
	if !readOnlyMethods[method] {
		return fmt.Errorf("%w：%s", ErrMethodNotAllowed, method)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("连接已关闭")
	}
	return c.write(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

// Close 先关闭 stdin 让子进程自行退出，超时后只终止这一个子进程并回收。
func (c *procConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	_ = c.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(closeGrace):
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		return <-done
	}
}
