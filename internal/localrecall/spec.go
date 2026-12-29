package localrecall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/recall"
)

const (
	DefaultModelName       = "Qwen3-Embedding-0.6B-Q8_0"
	DefaultModelRevision   = "370f27d7550e0def9b39c1f16d3fbaa13aa67728"
	DefaultModelFilename   = "Qwen3-Embedding-0.6B-Q8_0.gguf"
	DefaultModelSHA256     = "06507c7b42688469c4e7298b0a1e16deff06caf291cf0a5b278c308249c3e439"
	DefaultModelSizeBytes  = int64(639150592)
	DefaultEmbeddingDim    = 1024
	DefaultTemplateVersion = "qwen3-instruct-v1"
	DefaultInstruction     = "Retrieve the capability that best fulfills the requested action and deliverable."
	DefaultMinScore        = 0.45
	DefaultThreads         = 4
	DefaultContextSize     = 1024
	DefaultMaxDocRunes     = 700
	DefaultMaxQueryRunes   = 450
	DefaultStartupTimeout  = 30 * time.Second
	DefaultRequestTimeout  = 10 * time.Second
	DefaultIdleTimeout     = 5 * time.Minute
)

var (
	ErrNotInstalled        = errors.New("localrecall: 本地语义模型尚未安装")
	ErrModelDisabled       = errors.New("localrecall: 本地语义模型已关闭")
	ErrWeightCorrupted     = errors.New("localrecall: 本地模型权重缺失或校验失败")
	ErrOfflineOnly         = errors.New("localrecall: 仅允许离线安装本地权重文件，禁止远程路径或联网下载")
	ErrServerBinaryMissing = errors.New("localrecall: 本地 llama-server 可执行文件不可用")
	ErrInvalidConfig       = errors.New("localrecall: 配置参数无效")
	ErrRuntimeUnavailable  = errors.New("localrecall: 本地语义推理进程不可用")
)

type ModelSpec struct {
	Name      string `json:"name"`
	Revision  string `json:"revision"`
	Filename  string `json:"filename"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Dim       int    `json:"dim"`
}

func DefaultModelSpec() ModelSpec {
	return ModelSpec{
		Name: DefaultModelName, Revision: DefaultModelRevision, Filename: DefaultModelFilename,
		SHA256: DefaultModelSHA256, SizeBytes: DefaultModelSizeBytes, Dim: DefaultEmbeddingDim,
	}
}

func (s ModelSpec) ModelID() string { return s.Name + "@" + s.Revision }

func ValidateModelSpec(s ModelSpec) error {
	if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.Revision) == "" || strings.TrimSpace(s.Filename) == "" {
		return fmt.Errorf("%w: 模型名称、修订号或文件名不能为空", ErrInvalidConfig)
	}
	if _, err := hex.DecodeString(s.SHA256); len(s.SHA256) != 64 || err != nil {
		return fmt.Errorf("%w: 模型 SHA-256 摘要必须为 64 位十六进制", ErrInvalidConfig)
	}
	if s.SizeBytes <= 0 || s.Dim <= 0 {
		return fmt.Errorf("%w: 模型字节数与向量维度必须大于 0", ErrInvalidConfig)
	}
	return nil
}

type Config struct {
	DataDir            string
	ServerBinary       string
	Spec               *ModelSpec
	TemplateVersion    string
	DefaultInstruction string
	MinScore           float64
	DisableMinScore    bool
	MaxDocRunes        int
	MaxQueryRunes      int
	Threads            int
	ContextSize        int
	StartupTimeout     time.Duration
	RequestTimeout     time.Duration
	IdleTimeout        time.Duration
	Embedder           Embedder
}

type InstallOptions struct {
	// ReferenceOnly 仅校验并登记只读路径，不复制权重文件，绝不改动原文件。
	ReferenceOnly bool
	Disabled      bool
}

type RuntimeInfo struct {
	Running    bool      `json:"running"`
	Detached   bool      `json:"detached,omitempty"`
	PID        int       `json:"pid,omitempty"`
	Host       string    `json:"host,omitempty"`
	Port       int       `json:"port,omitempty"`
	WeightPath string    `json:"weight_path,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
}

type CacheStats struct {
	RefCount        int    `json:"ref_count"`
	VectorFileCount int    `json:"vector_file_count"`
	CacheBytes      int64  `json:"cache_bytes"`
	CacheDir        string `json:"cache_dir"`
	DBPath          string `json:"db_path"`
}

type ModelStatus struct {
	Installed          bool        `json:"installed"`
	Enabled            bool        `json:"enabled"`
	Ready              bool        `json:"ready"`
	Running            bool        `json:"running"`
	Verified           bool        `json:"verified"`
	ReferenceOnly      bool        `json:"reference_only,omitempty"`
	ModelID            string      `json:"model_id"`
	Revision           string      `json:"revision"`
	WeightPath         string      `json:"weight_path,omitempty"`
	ExpectedSHA256     string      `json:"expected_sha256"`
	ActualSHA256       string      `json:"actual_sha256,omitempty"`
	ExpectedBytes      int64       `json:"expected_bytes"`
	ActualBytes        int64       `json:"actual_bytes,omitempty"`
	TemplateVersion    string      `json:"template_version"`
	ServerBinary       string      `json:"server_binary"`
	ServerBinaryExists bool        `json:"server_binary_exists"`
	Runtime            RuntimeInfo `json:"runtime"`
	Cache              CacheStats  `json:"cache"`
	InstalledAt        time.Time   `json:"installed_at,omitempty"`
	Reason             string      `json:"reason,omitempty"`
}

func homeJoin(fallback string, parts ...string) string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return fallback
	}
	return filepath.Join(append([]string{home}, parts...)...)
}

func DefaultHostModelPath() string {
	return homeJoin("", ".cache", "teda", "models", "Qwen3-Embedding-0.6B-GGUF", DefaultModelRevision, DefaultModelFilename)
}

func DefaultServerBinary() string {
	return strOrDefault(os.Getenv("TEDA_LLAMA_SERVER"), homeJoin("llama-server", "llama.cpp-qwen4exp", "build", "bin", "llama-server"))
}

func DefaultDataDir() string {
	return strOrDefault(os.Getenv("TEDA_LOCALRECALL_DIR"), homeJoin(filepath.Join(os.TempDir(), "teda-localrecall"), ".cache", "teda", "localrecall"))
}

func isRemoteRef(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{"http://", "https://", "ftp://", "hf://", "s3://", "gs://", "file://", "ssh://"} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func VerifyWeightFile(ctx context.Context, path string, spec ModelSpec, checkHash bool) (int64, string, error) {
	ctx = bgCtx(ctx)
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	if strings.TrimSpace(path) == "" || isRemoteRef(path) {
		return 0, "", fmt.Errorf("%w: 权重路径无效", ErrOfflineOnly)
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0, "", fmt.Errorf("%w: 权重文件缺失或不是普通文件", ErrWeightCorrupted)
	}
	if info.Size() != spec.SizeBytes {
		return info.Size(), "", fmt.Errorf("%w: 权重长度不匹配（期望 %d，实际 %d）", ErrWeightCorrupted, spec.SizeBytes, info.Size())
	}
	if !checkHash {
		return info.Size(), "", nil
	}
	total, sum, err := copyAndHashFile(ctx, io.Discard, path, spec.SizeBytes)
	if err != nil {
		if isCtxErr(err) {
			return total, "", err
		}
		return total, "", fmt.Errorf("%w: 读取权重文件失败: %v", ErrWeightCorrupted, err)
	}
	if total != spec.SizeBytes || !strings.EqualFold(sum, spec.SHA256) {
		return total, sum, fmt.Errorf("%w: 权重校验不匹配（字节 %d/%d，摘要 %s）", ErrWeightCorrupted, total, spec.SizeBytes, sum)
	}
	return total, sum, nil
}

func FormatQuery(instruction, queryText string, maxRunes int) string {
	return "Instruct: " + strOrDefault(instruction, DefaultInstruction) + "\nQuery:" + truncateRunes(strings.TrimSpace(queryText), maxRunes)
}

func FormatEntryText(entry recall.Entry, maxRunes int) string {
	title, text := strings.TrimSpace(entry.Title), strings.TrimSpace(entry.Text)
	body := title
	switch {
	case title != "" && text != "" && !strings.Contains(text, title):
		body = title + "：" + text
	case text != "":
		body = text
	}
	var kw []string
	for _, k := range entry.Keywords {
		if t := strings.TrimSpace(k); t != "" {
			kw = append(kw, t)
		}
	}
	if len(kw) > 0 {
		if body == "" {
			body = strings.Join(kw, "、")
		} else {
			body += "；关键词：" + strings.Join(kw, "、")
		}
	}
	return truncateRunes(body, maxRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func NormalizeL2(vec []float32) ([]float32, error) {
	if len(vec) == 0 {
		return nil, fmt.Errorf("%w: 向量为空", ErrRuntimeUnavailable)
	}
	var sumSq float64
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%w: 向量包含非法浮点值", ErrRuntimeUnavailable)
		}
		sumSq += f * f
	}
	norm := math.Sqrt(sumSq)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil, fmt.Errorf("%w: 向量范数为零", ErrRuntimeUnavailable)
	}
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = float32(float64(v) / norm)
	}
	return out, nil
}

func DotProduct(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

func bgCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func isCtxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func strOrDefault(v, def string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return def
}

func orDefault[T int | time.Duration](v, def T) T {
	if v <= 0 {
		return def
	}
	return v
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// copyAndHashFile 流式读取 srcPath 写入 dst 并计算 SHA-256；limit>0 时超过上限立即报错。
func copyAndHashFile(ctx context.Context, dst io.Writer, srcPath string, limit int64) (int64, string, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()

	h := sha256.New()
	var r io.Reader = ctxReader{ctx: bgCtx(ctx), r: f}
	if limit > 0 {
		r = io.LimitReader(r, limit+1)
	}
	n, err := io.Copy(io.MultiWriter(dst, h), r)
	if err != nil {
		return n, "", err
	}
	if limit > 0 && n > limit {
		return n, "", fmt.Errorf("文件超出预期长度 %d", limit)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// stageFile 在目标同目录创建临时文件、写入并调整为最终权限，出错自动删除临时文件。
func stageFile(destPath string, perm os.FileMode, write func(io.Writer) error) (tmpName string, err error) {
	dir := filepath.Dir(destPath)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	tmpName = tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return "", err
	}
	if err = write(tmp); err != nil {
		return "", err
	}
	if err = tmp.Close(); err != nil {
		return "", err
	}
	if perm != 0o600 {
		if err = os.Chmod(tmpName, perm); err != nil {
			return "", err
		}
	}
	return tmpName, nil
}

func writeFileAtomic(path string, perm os.FileMode, write func(io.Writer) error) error {
	tmpName, err := stageFile(path, perm, write)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func writeJSONAtomic(path string, v any, perm os.FileMode) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, perm, func(w io.Writer) error {
		_, err := w.Write(append(raw, '\n'))
		return err
	})
}
