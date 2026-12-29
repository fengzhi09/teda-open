package promptadmin

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"teda/internal/budget"
	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

const maxEvaluationFile = 128 << 10

type evaluationFiles struct {
	Cases []evaluationCase `json:"cases"`
}

type evaluationModelFile struct {
	Model l3model.ModelConfig `json:"model"`
	Price *evaluationPrice    `json:"price,omitempty"`
}

type evaluationPrice struct {
	Currency   string `json:"currency"`
	InputRate  int64  `json:"input_rate"`
	OutputRate int64  `json:"output_rate"`
}

// LoadEvaluation freezes explicitly selected local samples and model settings before starting the web server.
func LoadEvaluation(samplesFile, modelFile string, maxCases int, timeout time.Duration) (*Evaluation, error) {
	if maxCases < 1 || maxCases > 20 || timeout < time.Second || timeout > 5*time.Minute {
		return nil, errors.New("评测须指定 1 至 20 个样本上限和 1 至 300 秒时限")
	}
	sampleRaw, err := readEvaluationFile(samplesFile)
	if err != nil {
		return nil, errors.New("无法读取本机评测样本文件")
	}
	var suite evaluationFiles
	if uiprotocol.DecodeStrict(sampleRaw, &suite) != nil || len(suite.Cases) == 0 || len(suite.Cases) > maxCases {
		return nil, errors.New("评测样本格式无效或超出样本上限")
	}
	seen := make(map[string]bool, len(suite.Cases))
	for _, sample := range suite.Cases {
		if !validEvaluationText(sample.ID, 96) || strings.IndexFunc(sample.ID, unicode.IsControl) >= 0 || seen[sample.ID] ||
			!validEvaluationText(sample.Input, 16<<10) || !validEvaluationText(sample.Expected, 16<<10) {
			return nil, errors.New("评测样本标识重复，或样本字段无效")
		}
		seen[sample.ID] = true
	}

	modelRaw, err := readEvaluationFile(modelFile)
	if err != nil {
		return nil, errors.New("无法读取本机评测模型文件")
	}
	var config evaluationModelFile
	if uiprotocol.DecodeStrict(modelRaw, &config) != nil {
		return nil, errors.New("评测模型文件格式无效")
	}
	rawURL, err := url.Parse(config.Model.BaseURL)
	if err != nil || rawURL.Scheme != "http" || rawURL.User != nil || rawURL.RawQuery != "" || rawURL.ForceQuery ||
		rawURL.Fragment != "" ||
		(rawURL.Hostname() != "127.0.0.1" && rawURL.Hostname() != "::1") {
		return nil, errors.New("评测模型须为指定端口的本机回环 HTTP 服务")
	}
	port, err := strconv.Atoi(rawURL.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("评测模型须为指定端口的本机回环 HTTP 服务")
	}
	if config.Model.APIKey != "" {
		return nil, errors.New("评测模型凭据请通过 api_key_env 引用")
	}
	opts, err := l3model.Load(l3model.LoadOptions{
		Explicit: &l3model.Config{Mode: l3model.ModeIndependent, Model: config.Model},
	})
	if err != nil {
		return nil, err
	}
	if err := (budget.Model{Requested: opts.Model.Model}).Validate(); err != nil {
		return nil, errors.New("评测模型名称无效")
	}
	if opts.Model.APIKeyEnv != "" && opts.Model.APIKey == "" {
		return nil, errors.New("评测模型的凭据环境变量为空")
	}
	if opts.Model.TimeoutSeconds < 0 || opts.Model.TimeoutSeconds > 300 {
		return nil, errors.New("模型的单次请求时限无效")
	}
	price := budget.Default()
	price.Model = opts.Model.Model
	if config.Price != nil {
		price.Currency = config.Price.Currency
		price.InputRate = config.Price.InputRate
		price.OutputRate = config.Price.OutputRate
		if err := price.Validate(); err != nil {
			return nil, errors.New("评测模型参考价格无效")
		}
	}

	modelTimeout := time.Duration(opts.Model.TimeoutSeconds) * time.Second
	opts.Model.TimeoutSeconds = 0
	client, err := l3model.NewClient(opts.Model, &http.Client{
		Transport: &http.Transport{
			DialContext:     (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	if err != nil {
		return nil, err
	}
	return &Evaluation{
		modelName: opts.Model.Model, model: client, price: price, cases: suite.Cases,
		suiteSHA: evaluationDigest(string(sampleRaw)), timeout: timeout, modelTimeout: modelTimeout,
		runs: make(map[string]*evaluationRun),
	}, nil
}

func validEvaluationText(s string, max int) bool {
	return len(s) <= max && strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func readEvaluationFile(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("评测文件须为普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	file, err := f.Stat()
	if err != nil || !os.SameFile(before, file) {
		return nil, errors.New("评测文件发生变化")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxEvaluationFile+1))
	if err != nil || len(raw) > maxEvaluationFile || !utf8.Valid(raw) {
		return nil, fmt.Errorf("评测文件须为不超过 %d 字节的 UTF-8 文件", maxEvaluationFile)
	}
	return raw, nil
}
