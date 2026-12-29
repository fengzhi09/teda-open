// Package suiterun 负责目标看板与具体业务套件（如女装售前客服）之间的受控衔接：
// 预算解析与修订失效、命令防重、运行与交付落盘、以及本地用量统计。
package suiterun

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"teda/internal/goalbook"
)

const (
	// PresalesBudgetSubject 标识仅由后台受信流程发起的客服预算提问，HTTP 无法伪造。
	PresalesBudgetSubject = "suite:teda/customer-service:2:budget"

	// maxBudgetFen 限制单件预算上限（1000 万元），防止异常大数导致整型溢出。
	maxBudgetFen int64 = 1_000_000_000
)

var (
	ErrInvalidBudget = errors.New("预算格式不合法，请输入正数人民币金额，最多两位小数，例如 300 或 299.50")
	budgetPrefixes   = []string{"¥", "￥", "CNY", "cny", "RMB", "rmb"}
	budgetSuffixes   = []string{"人民币", "元"}
)

// ParseBudgetFen 解析人民币预算（元或分）为整数分；拒绝空值、负数、零、非数字及超两位小数。
func ParseBudgetFen(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "+-eE") {
		return 0, ErrInvalidBudget
	}
	if num, ok := strings.CutSuffix(s, "分"); ok {
		fen, err := parsePositiveDigits(strings.TrimSpace(num))
		if err != nil || fen <= 0 || fen > maxBudgetFen {
			return 0, ErrInvalidBudget
		}
		return fen, nil
	}

	s = trimOneAffix(trimOneAffix(s, budgetPrefixes, strings.CutPrefix), budgetSuffixes, strings.CutSuffix)
	yuanPart, fracPart, hasDot := strings.Cut(s, ".")
	yuan, err := parsePositiveDigits(yuanPart)
	if err != nil || yuan > maxBudgetFen/100 {
		return 0, ErrInvalidBudget
	}
	var fracFen int64
	if hasDot {
		if len(fracPart) == 0 || len(fracPart) > 2 {
			return 0, ErrInvalidBudget
		}
		if fracFen, err = parsePositiveDigits(fracPart); err != nil {
			return 0, ErrInvalidBudget
		}
		if len(fracPart) == 1 {
			fracFen *= 10
		}
	}
	total := yuan*100 + fracFen
	if total <= 0 || total > maxBudgetFen {
		return 0, ErrInvalidBudget
	}
	return total, nil
}

func trimOneAffix(s string, affixes []string, cut func(string, string) (string, bool)) string {
	for _, a := range affixes {
		if rest, ok := cut(s, a); ok {
			return strings.TrimSpace(rest)
		}
	}
	return s
}

func parsePositiveDigits(s string) (int64, error) {
	if s == "" || strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return 0, ErrInvalidBudget
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, ErrInvalidBudget
	}
	return v, nil
}

// ExtractValidBudgetFen 仅从当前目标最新 SpecRevision 下、本套件受信预算问题的最新有效答复中提取预算。
// 用户编辑目标或切换套件会递增 SpecRevision，从而自动使旧预算失效。
func ExtractValidBudgetFen(g goalbook.Goal) (*int64, bool) {
	for i := len(g.QuestionHistory) - 1; i >= 0; i-- {
		q := g.QuestionHistory[i]
		if q.Subject != PresalesBudgetSubject || q.SpecRevision != g.SpecRevision ||
			q.Status != goalbook.QuestionAnswered || q.Answer == nil || q.Answer.Canceled || q.Answer.Skipped {
			continue
		}
		raw := strings.TrimSpace(q.Answer.Text)
		if raw == "" && q.Answer.UsedCustom {
			raw = strings.TrimSpace(q.Answer.CustomText)
		}
		if raw == "" && len(q.Answer.SelectedIDs) == 1 {
			raw = strings.TrimSpace(q.Answer.SelectedIDs[0]) + "分"
		}
		if fen, err := ParseBudgetFen(raw); err == nil {
			return &fen, true
		}
	}
	return nil, false
}

// FormatYuanFen 将分格式化为简洁中文金额字符串，用于内部依据展示。
func FormatYuanFen(fen int64) string {
	if fen%100 == 0 {
		return fmt.Sprintf("%d 元", fen/100)
	}
	if fen < 0 {
		return fmt.Sprintf("%.2f 元", float64(fen)/100)
	}
	return fmt.Sprintf("%d.%02d 元", fen/100, fen%100)
}

// FormatMoneyFen 按币种将整数分格式化为易读金额（CNY 沿用中文“元”，其余币种附 3 位 ISO 币种代码）。
func FormatMoneyFen(currency string, fen int64) string {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if cur == "" || cur == "CNY" {
		return FormatYuanFen(fen)
	}
	if fen%100 == 0 {
		return fmt.Sprintf("%d %s", fen/100, cur)
	}
	if fen < 0 {
		return fmt.Sprintf("%.2f %s", float64(fen)/100, cur)
	}
	return fmt.Sprintf("%d.%02d %s", fen/100, fen%100, cur)
}

// ParseBudgetFenWithCurrency 解析预算金额及可选 3 位 ISO 币种前缀/后缀（如 "300"、"299.50 元"、"USD 50"、"50 USD"）。
// 若输入未声明币种，currency 返回空串；若为人民币符号（¥/￥/RMB/CNY/元/分），currency 返回 "CNY"。
func ParseBudgetFenWithCurrency(raw string) (int64, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "+-eE") {
		return 0, "", ErrInvalidBudget
	}
	if fen, err := ParseBudgetFen(s); err == nil {
		cur := ""
		upper := strings.ToUpper(s)
		if strings.HasPrefix(s, "¥") || strings.HasPrefix(s, "￥") ||
			strings.HasPrefix(upper, "CNY") || strings.HasPrefix(upper, "RMB") ||
			strings.HasSuffix(s, "元") || strings.HasSuffix(s, "人民币") || strings.HasSuffix(s, "分") {
			cur = "CNY"
		}
		return fen, cur, nil
	}
	// 支持 "<ISO> <amount>" 或 "<amount> <ISO>"（如 "USD 50" 或 "50.5 USD"）。
	parts := strings.Fields(s)
	if len(parts) == 2 {
		if cur, err := ParseCurrencyAnswer(parts[0]); err == nil {
			if fen, perr := ParseBudgetFen(parts[1]); perr == nil {
				return fen, cur, nil
			}
		}
		if cur, err := ParseCurrencyAnswer(parts[1]); err == nil {
			if fen, perr := ParseBudgetFen(parts[0]); perr == nil {
				return fen, cur, nil
			}
		}
	}
	// 支持无空格拼接，如 "USD50" 或 "50USD"。
	if len(s) > 3 {
		if cur, err := ParseCurrencyAnswer(s[:3]); err == nil {
			if fen, perr := ParseBudgetFen(s[3:]); perr == nil {
				return fen, cur, nil
			}
		}
		if cur, err := ParseCurrencyAnswer(s[len(s)-3:]); err == nil {
			if fen, perr := ParseBudgetFen(s[:len(s)-3]); perr == nil {
				return fen, cur, nil
			}
		}
	}
	return 0, "", ErrInvalidBudget
}

// ParseCurrencyAnswer 校验 3 位大写 ISO 币种代码。
func ParseCurrencyAnswer(raw string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if len(s) != 3 {
		return "", fmt.Errorf("币种 %q 非法，须为 3 位大写 ISO 代码（例如 CNY、USD）", raw)
	}
	for i := 0; i < 3; i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return "", fmt.Errorf("币种 %q 非法，须为 3 位大写 ISO 代码（例如 CNY、USD）", raw)
		}
	}
	return s, nil
}

// ParseLimitAnswer 解析并校验顾客期望推荐款数。
func ParseLimitAnswer(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "款")
	s = strings.TrimSpace(s)
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 || v > presalesLimitMax {
		return 0, fmt.Errorf("推荐款数 %q 非法，须为 1 至 %d 之间的正整数", raw, presalesLimitMax)
	}
	return v, nil
}

const presalesLimitMax = 20
