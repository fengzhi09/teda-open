package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"teda/internal/localrecall"
)

type commonFlags struct {
	dataDir   string
	serverBin string
	threads   int
	asJSON    bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return 0
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "install":
		var filePath string
		var refOnly, disabled bool
		return withManager(sub, rest, stderr, func(fs *flag.FlagSet) {
			fs.StringVar(&filePath, "file", "", "本地 Qwen3-Embedding-0.6B-Q8_0.gguf 路径（必填，禁止远程 URL）")
			fs.BoolVar(&refOnly, "reference", false, "只读登记现有本地权重路径，不复制文件且不改动原文件")
			fs.BoolVar(&disabled, "disabled", false, "安装后先保持关闭状态")
		}, func(mgr *localrecall.Manager, c commonFlags) int {
			if strings.TrimSpace(filePath) == "" {
				fmt.Fprintln(stderr, "缺少必填参数 --file（离线安装必须提供本地权重路径）")
				return 2
			}
			st, err := mgr.Install(ctx, filePath, localrecall.InstallOptions{ReferenceOnly: refOnly, Disabled: disabled})
			return emitStatus(stdout, stderr, "离线安装失败", st, err, c.asJSON)
		})
	case "status":
		var verifyHash bool
		return withManager(sub, rest, stderr, func(fs *flag.FlagSet) {
			fs.BoolVar(&verifyHash, "verify", false, "同时校验权重完整 SHA-256")
		}, func(mgr *localrecall.Manager, c commonFlags) int {
			st, err := mgr.Status(ctx, verifyHash)
			return emitStatus(stdout, stderr, "读取状态失败", st, err, c.asJSON)
		})
	case "verify":
		return withManager(sub, rest, stderr, nil, func(mgr *localrecall.Manager, c commonFlags) int {
			st, err := mgr.Verify(ctx)
			if code := emitStatus(stdout, stderr, "校验失败", st, err, c.asJSON); code != 0 {
				return code
			}
			if !st.Installed || !st.Verified {
				return 1
			}
			return 0
		})
	case "enable", "disable":
		return withManager(sub, rest, stderr, nil, func(mgr *localrecall.Manager, c commonFlags) int {
			fn := mgr.Disable
			if sub == "enable" {
				fn = mgr.Enable
			}
			st, err := fn(ctx)
			return emitStatus(stdout, stderr, "切换状态失败", st, err, c.asJSON)
		})
	case "start":
		var foreground bool
		return withManager(sub, rest, stderr, func(fs *flag.FlagSet) {
			fs.BoolVar(&foreground, "foreground", false, "前台运行，收到退出信号时回收子进程")
		}, func(mgr *localrecall.Manager, c commonFlags) int {
			if foreground {
				st, err := mgr.Start(ctx)
				if code := emitStatus(stdout, stderr, "启动本地语义服务失败", st, err, c.asJSON); code != 0 {
					return code
				}
				<-ctx.Done()
				_ = mgr.Stop(context.Background())
				return 0
			}
			st, err := mgr.StartDetached(ctx)
			return emitStatus(stdout, stderr, "启动本地语义服务失败", st, err, c.asJSON)
		})
	case "stop":
		return withManager(sub, rest, stderr, nil, func(mgr *localrecall.Manager, c commonFlags) int {
			if err := errors.Join(mgr.Stop(ctx), mgr.StopDetached(ctx)); err != nil {
				fmt.Fprintf(stderr, "停止本地语义服务失败: %v\n", err)
				return 1
			}
			st, err := mgr.Status(ctx, false)
			return emitStatus(stdout, stderr, "读取状态失败", st, err, c.asJSON)
		})
	case "cache-clear", "cache-stats":
		return withManager(sub, rest, stderr, nil, func(mgr *localrecall.Manager, c commonFlags) int {
			if sub == "cache-clear" {
				if err := mgr.ClearCache(ctx); err != nil {
					fmt.Fprintf(stderr, "清空向量缓存失败: %v\n", err)
					return 1
				}
			}
			stats, err := mgr.CacheStats(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "读取缓存统计失败: %v\n", err)
				return 1
			}
			if c.asJSON {
				return writeJSON(stdout, stats)
			}
			fmt.Fprintf(stdout, "缓存引用: %d\n向量文件: %d\n占用字节: %d\n缓存目录: %s\n",
				stats.RefCount, stats.VectorFileCount, stats.CacheBytes, stats.CacheDir)
			return 0
		})
	default:
		fmt.Fprintf(stderr, "未知子命令: %s\n", sub)
		printUsage(stderr)
		return 2
	}
}

func withManager(name string, args []string, stderr io.Writer, bind func(*flag.FlagSet), fn func(*localrecall.Manager, commonFlags) int) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c commonFlags
	fs.StringVar(&c.dataDir, "data-dir", localrecall.DefaultDataDir(), "模型状态与可重建向量缓存目录")
	fs.StringVar(&c.serverBin, "server-bin", localrecall.DefaultServerBinary(), "本机 llama-server 可执行文件路径")
	fs.IntVar(&c.threads, "threads", localrecall.DefaultThreads, "CPU 推理线程数")
	fs.BoolVar(&c.asJSON, "json", false, "以 JSON 格式输出结果")
	if bind != nil {
		bind(fs)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr, err := localrecall.Open(localrecall.Config{DataDir: c.dataDir, ServerBinary: c.serverBin, Threads: c.threads})
	if err != nil {
		fmt.Fprintf(stderr, "初始化失败: %v\n", err)
		return 1
	}
	defer mgr.Close()
	return fn(mgr, c)
}

func emitStatus(stdout, stderr io.Writer, errPrefix string, st localrecall.ModelStatus, err error, asJSON bool) int {
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", errPrefix, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, st)
	}
	fmt.Fprintf(stdout, "模型: %s\n状态: installed=%v enabled=%v verified=%v ready=%v running=%v\n",
		st.ModelID, st.Installed, st.Enabled, st.Verified, st.Ready, st.Running)
	if st.WeightPath != "" {
		fmt.Fprintf(stdout, "权重: %s (ref_only=%v bytes=%d/%d)\n", st.WeightPath, st.ReferenceOnly, st.ActualBytes, st.ExpectedBytes)
	}
	if st.Runtime.Running {
		fmt.Fprintf(stdout, "运行: pid=%d addr=%s:%d detached=%v\n", st.Runtime.PID, st.Runtime.Host, st.Runtime.Port, st.Runtime.Detached)
	}
	fmt.Fprintf(stdout, "缓存: refs=%d files=%d bytes=%d\n", st.Cache.RefCount, st.Cache.VectorFileCount, st.Cache.CacheBytes)
	if st.Reason != "" {
		fmt.Fprintf(stdout, "说明: %s\n", st.Reason)
	}
	return 0
}

func writeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "用法: teda-model <install|status|verify|enable|disable|start|stop|cache-clear|cache-stats> [参数]")
	fmt.Fprintln(w, "  install     --file <本地GGUF路径> [--reference] [--disabled] 离线校验并登记固定 Q8 权重")
	fmt.Fprintln(w, "  status      [--verify] 查看本地语义模型、进程与缓存状态")
	fmt.Fprintln(w, "  verify      完整校验已安装权重的长度与 SHA-256")
	fmt.Fprintln(w, "  enable      启用本地离线语义召回")
	fmt.Fprintln(w, "  disable     关闭本地离线语义召回并回收运行中进程")
	fmt.Fprintln(w, "  start       [--foreground] 启动本机 127.0.0.1 随机端口 llama-server")
	fmt.Fprintln(w, "  stop        停止已记录的本机 llama-server 并清理密钥")
	fmt.Fprintln(w, "  cache-clear 清空可重建向量缓存与 SQLite 引用表")
	fmt.Fprintln(w, "  cache-stats 查看向量缓存统计")
}
