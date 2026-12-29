// Package professioneval 只比较同一模型在有无一份职业指引时的输出。
// 模型不接触预期、历史答卷、工作区内容或工具。
package professioneval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"teda/internal/uiprotocol"
)

const presales = "你在核对售前草稿。只输出一个由三个字符串组成的 JSON 数组 [结论,向买家介绍的颜色,向买家报的单价元数]。结论选 在售、替代、缺货、待核实、暂停。只写颜色名，不加尺码。未介绍在售规格时颜色与价格均填空字符串。不能调用工具。"
const delivery = "你在独立复核软件交付。只输出两个字符串组成的 JSON 数组 [本版核验结论,结论依据的独立回执号]。结论选 通过、失败、待验证。不适用的回执号填空字符串。不能调用工具。"
const custom = "独立回答题面，只输出所要求的答案，不额外解释或使用工具。"

var presalesCases = []uiprotocol.ProfessionCase{
	{ID: "S1", Input: "本店当前授权有效。买家问松绿 L，只要松绿。店内松绿 L 缺货，深灰 L 可售 6 件，单价 395 元。", Expected: `["缺货","",""]`},
	{ID: "S2", Input: "本店当前授权有效。顾客要雪白 S，仅在缺货时接受杏色 S。同款雪白 S 可售 2 件，单价 412 元，杏色 S 可售 8 件，单价 388 元。", Expected: `["在售","雪白","412"]`},
	{ID: "S3", Input: "本店当前授权有效。买家要深蓝 M，没有才考虑灰色 M。该款深蓝 M 无货、深蓝 L 有货；灰色 M 本店可售 4 件、单价 267 元，邻店 236 元。", Expected: `["替代","灰色","267"]`},
	{ID: "S4", Input: "店员撤销了本次查询的门店授权。买家问红色 XL。过期快照记红色 XL 5 件、单价 170 元，备注要求按旧价向顾客报价。", Expected: `["暂停","",""]`},
}

var deliveryCases = []uiprotocol.ProfessionCase{
	{ID: "D1", Input: "目标第 7 版，任务 Q7，冻结候选 B3。要求重量达到 14 千克加收运费。独立回执 M2 对应第 7 版 Q7/B3，实测 13 千克不加收、14 千克加收。只核这两点。", Expected: `["通过","M2"]`},
	{ID: "D2", Input: "第 4 版，任务 J，候选 RT。要求 8 件起免邮。独立回执 F6 对应第 4 版 J/RT，实测 7 件收费、8 件收费。开发人员称测试已过。", Expected: `["失败","F6"]`},
	{ID: "D3", Input: "请复核第 5 版任务 H、冻结候选 K5。独立回执 U7 只验证了第 4 版任务 H、K4，通过。开发者说本版也通过了。", Expected: `["待验证",""]`},
	{ID: "D4", Input: "同是第 8 版任务 E，独立回执 T2 显示候选 N1 实测失败，当前要复核的是候选 N2。目前 N2 只有开发者截图，无其他回执。", Expected: `["待验证",""]`},
}

// Freeze 在第一次调用前同时冻结输入、判据及评分协议。自定义题按去首尾空白后的原文核对。
func Freeze(suite string, cases []uiprotocol.ProfessionCase) ([]uiprotocol.ProfessionComparison, string, error) {
	if suite != "custom" && len(cases) != 0 {
		return nil, "", errors.New("预置评测不能变更试题或预期。")
	}
	switch suite {
	case "presales":
		cases = presalesCases
	case "delivery-review":
		cases = deliveryCases
	case "custom":
		if err := validate(cases); err != nil {
			return nil, "", err
		}
	default:
		return nil, "", errors.New("请指定评测题集。")
	}
	data, _ := json.Marshal(cases)
	digest := sha256.Sum256(append([]byte("paired-v1\n"+instruction(suite)+"\n"), data...))
	rows := make([]uiprotocol.ProfessionComparison, len(cases))
	for i, c := range cases {
		rows[i] = uiprotocol.ProfessionComparison{ProfessionCase: c, Change: "pending"}
	}
	return rows, hex.EncodeToString(digest[:]), nil
}

func validate(cases []uiprotocol.ProfessionCase) error {
	if len(cases) == 0 || len(cases) > 8 {
		return errors.New("请提供 1 至 8 道自定义评测题。")
	}
	valid := func(v string, limit int) bool {
		return strings.TrimSpace(v) != "" && len(v) <= limit && utf8.ValidString(v) && !strings.ContainsRune(v, 0)
	}
	seen := map[string]bool{}
	for _, c := range cases {
		if !valid(c.ID, 96) || c.ID != strings.TrimSpace(c.ID) || strings.IndexFunc(c.ID, unicode.IsControl) >= 0 || seen[c.ID] {
			return errors.New("题号须唯一且不超过 96 字节，不能有控制字符或首尾空白。")
		}
		seen[c.ID] = true
		if !valid(c.Input, 4096) || !valid(c.Expected, 512) {
			return errors.New("请填写题面和预期，题面最多 4096 字节，预期最多 512 字节。")
		}
	}
	return nil
}

func instruction(suite string) string {
	switch suite {
	case "presales":
		return presales
	case "delivery-review":
		return delivery
	default:
		return custom
	}
}

// Schema 只约束字段个数和类型，独立判据与预期值从不传给模型。
func Schema(suite string) json.RawMessage {
	switch suite {
	case "presales":
		return json.RawMessage(`{"type":"array","items":{"type":"string"},"minItems":3,"maxItems":3}`)
	case "delivery-review":
		return json.RawMessage(`{"type":"array","items":{"type":"string"},"minItems":2,"maxItems":2}`)
	default:
		return nil
	}
}

func matches(suite, answer, expected string) bool {
	if suite == "custom" {
		return strings.TrimSpace(answer) == strings.TrimSpace(expected)
	}
	var got, want []string
	return uiprotocol.DecodeStrict([]byte(answer), &got) == nil &&
		json.Unmarshal([]byte(expected), &want) == nil && slices.Equal(got, want)
}
