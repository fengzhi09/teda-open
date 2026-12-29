package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
)

// captureStdout 捕获单次 CLI 入口调用写到标准输出的文本，测试非并行执行。
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(&buf, r)
		done <- copyErr
	}()
	runErr := fn()
	_ = w.Close()
	os.Stdout = orig
	copyErr := <-done
	_ = r.Close()
	if copyErr != nil {
		t.Fatal(copyErr)
	}
	return buf.String(), runErr
}

func TestVersionAndHelpCLIOutput(t *testing.T) {
	fallback, sentinel := setupNoFallbackGuards(t)

	for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
		out, err := captureStdout(t, func() error { return run(args) })
		if err != nil {
			t.Fatalf("%v 返回错误：%v", args, err)
		}
		if strings.TrimSpace(out) != "teda 0.7.0-dev.20" {
			t.Fatalf("%v 输出 = %q，期望 %q", args, out, "teda 0.7.0-dev.20")
		}
	}

	for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}, {"chat", "--help"}} {
		out, err := captureStdout(t, func() error { return run(args) })
		if err != nil {
			t.Fatalf("%v 返回错误：%v", args, err)
		}
		if out != usage {
			t.Fatalf("%v 输出与 usage 不一致", args)
		}
		for _, stale := range []string{
			"0.5.0-preview.2", "0.5.0-preview.1", "0.6.0-dev.6", "0.6.0-dev.5", "0.6.0-dev.4", "0.6.0-dev.3",
			"16 步", "16步", "持久 L2 任务须经 teda init 与共享后台", "连接共享后台顺序：teda init",
		} {
			if strings.Contains(out, stale) {
				t.Fatalf("%v 输出仍含旧版本或过时引导 %q", args, stale)
			}
		}
	}

	assertNoFallbackTriggered(t, fallback, sentinel)
}
