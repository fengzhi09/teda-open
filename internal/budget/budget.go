// Package budget 计算参考费用并持久化用户手填的预算策略，不访问模型或账单。
package budget

import (
	"errors"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DefaultOutputTokens 是未指定参考输出长度时的 Token 数。
const DefaultOutputTokens = 1024

var (
	ErrInvalidSettings  = errors.New("budget: 设置无效")
	ErrRevisionMismatch = errors.New("budget: 设置修订不匹配")
	ErrOverflow         = errors.New("budget: 预算计算溢出")
)

// Settings 是用户配置。单价与阈值均使用百万分之一货币单位，0 单价表示未填写。
type Settings struct {
	Enabled      bool
	AutoSmall    bool
	Model        string
	Currency     string
	InputRate    int64
	OutputRate   int64
	Limit        int64
	OutputTokens int
	Revision     uint64
}

// Quote 是单轮参考估算。AutoSmall 仅在价格、开关和阈值均满足时为 true。
type Quote struct {
	InputTokens  int
	OutputTokens int
	Amount       int64
	Known        bool
	AutoSmall    bool
}

// Default 返回关闭预算且不含假价格的默认设置。
func Default() Settings {
	return Settings{Currency: "USD", OutputTokens: DefaultOutputTokens}
}

// Validate 拒绝未知币种、负价格、非法输出长度和控制字符。
func (s Settings) Validate() error {
	if !validCurrency(s.Currency) {
		return ErrInvalidSettings
	}
	if s.InputRate < 0 || s.OutputRate < 0 || s.Limit < 0 || s.OutputTokens <= 0 || len(s.Model) > 256 {
		return ErrInvalidSettings
	}
	if !utf8.ValidString(s.Model) {
		return ErrInvalidSettings
	}
	for _, r := range s.Model {
		if unicode.IsControl(r) {
			return ErrInvalidSettings
		}
	}
	return nil
}

// Estimate 仅估算输入可见文本与参考输出长度，不计工具或上下文，金额向上取整。
func Estimate(settings Settings, text string) (Quote, error) {
	if err := settings.Validate(); err != nil {
		return Quote{}, err
	}
	var ascii, other int64
	for _, r := range text {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
	}
	inputTokens, err := checkedAdd(other, ascii/4)
	if err != nil || ascii%4 != 0 {
		if err == nil {
			inputTokens, err = checkedAdd(inputTokens, 1)
		}
		if err != nil {
			return Quote{}, err
		}
	}
	quote := Quote{InputTokens: int(inputTokens), OutputTokens: settings.OutputTokens}
	quote.Known = strings.TrimSpace(settings.Model) != "" && settings.InputRate > 0 && settings.OutputRate > 0
	if quote.Known {
		amount, err := referenceAmount(inputTokens, int64(settings.OutputTokens), settings.InputRate, settings.OutputRate)
		if err != nil {
			return Quote{}, err
		}
		quote.Amount = amount
	}
	quote.AutoSmall = settings.Enabled && quote.Known && settings.AutoSmall && quote.Amount <= settings.Limit
	return quote, nil
}

func validCurrency(currency string) bool {
	return currency == "USD" || currency == "CNY"
}

func referenceAmount(inputTokens, outputTokens, inputRate, outputRate int64) (int64, error) {
	micros, nanos, err := exactReferenceAmount(inputTokens, outputTokens, inputRate, outputRate)
	if err != nil {
		return 0, err
	}
	if nanos != 0 {
		return checkedAdd(micros, 1)
	}
	return micros, nil
}

func exactReferenceAmount(inputTokens, outputTokens, inputRate, outputRate int64) (int64, int64, error) {
	inputCost, err := checkedMultiply(inputTokens, inputRate)
	if err != nil {
		return 0, 0, err
	}
	outputCost, err := checkedMultiply(outputTokens, outputRate)
	if err != nil {
		return 0, 0, err
	}
	total, err := checkedAdd(inputCost, outputCost)
	if err != nil {
		return 0, 0, err
	}
	return total / 1_000_000, total % 1_000_000, nil
}

func checkedAdd(a, b int64) (int64, error) {
	if b < 0 || a > math.MaxInt64-b {
		return 0, ErrOverflow
	}
	return a + b, nil
}

func checkedMultiply(a, b int64) (int64, error) {
	if a < 0 || b < 0 || a != 0 && b > math.MaxInt64/a {
		return 0, ErrOverflow
	}
	return a * b, nil
}
