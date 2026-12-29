package backend

import (
	"strings"

	"teda/internal/conversation"
	"teda/internal/recall"
	"teda/internal/selection"
	"teda/internal/uiprotocol"
)

// projectChatGoalDimensions 在对话建议边界将模型提议的维度投影为严格合法的 BoardDimensions：
//   - 逐字段复用 validateBoardDimensions 校验，仅保留现有词表与看板允许集合内的合法规范值；
//   - 未识别的模型标签（描述句、看板拒绝的别名、非看板节点或未知词）仅视作无权限建议并忽略，
//     绝不猜测或改写为其他维度，也不因此让整份目标提议在只读预览阶段失效；
//   - 若模型在同一提议中混用互不兼容场景的合法维度（如编程与客服销售/女装类目或文件检索），
//     不让单侧维度借规则投影绕过澄清，仅保留 aftersales 硬排除边界，其余交预览按正文或原地澄清判定；
//   - 若模型显式填写了 deliverable/intent 但全部未识别、仅剩 presales/skirt/dress 等次级维度，
//     也不将残余次级维度提升为确定性维度（避免丢弃主维度后误导套件路由），仍仅保留 aftersales 硬排除边界；
//   - 人工或外部直接调用 ui.board.* / ui.goals.preview / ui.goals.start 仍走 validateBoardDimensions 严格拒绝非法值。
func projectChatGoalDimensions(raw conversation.GoalDimensions) uiprotocol.BoardDimensions {
	var (
		out                 uiprotocol.BoardDimensions
		rejectedDeliverable bool
		rejectedIntent      bool
	)

	if v := strings.TrimSpace(raw.Deliverable); v != "" {
		if norm, prob := validateBoardDimensions(uiprotocol.BoardDimensions{Deliverable: v}); prob == nil {
			out.Deliverable = norm.Deliverable
		} else {
			rejectedDeliverable = true
		}
	}
	if v := strings.TrimSpace(raw.Intent); v != "" {
		if norm, prob := validateBoardDimensions(uiprotocol.BoardDimensions{Intent: v}); prob == nil {
			out.Intent = norm.Intent
		} else {
			rejectedIntent = true
		}
	}
	if v := strings.TrimSpace(raw.Stage); v != "" {
		if norm, prob := validateBoardDimensions(uiprotocol.BoardDimensions{Stage: v}); prob == nil {
			out.Stage = norm.Stage
		}
	}
	if v := strings.TrimSpace(raw.DomainObject); v != "" {
		if norm, prob := validateBoardDimensions(uiprotocol.BoardDimensions{DomainObject: v}); prob == nil {
			out.DomainObject = norm.DomainObject
		}
	}

	if boardDimsEmpty(out) {
		return uiprotocol.BoardDimensions{}
	}

	// 主能力维度（deliverable/intent）曾由模型填写但均未通过词表校验时，不把残余次级维度提升为正向确定路由，
	// 仅保留硬排除边界 stage=aftersales，其余交由后续预览与原地澄清处理。
	if (rejectedDeliverable || rejectedIntent) && out.Deliverable == "" && out.Intent == "" {
		return preserveHardExclusionDimension(out)
	}

	tax, err := selection.DefaultTaxonomy()
	if err != nil {
		return uiprotocol.BoardDimensions{}
	}
	if chatGoalDimensionsMixScenes(tax, out) {
		return preserveHardExclusionDimension(out)
	}

	norm, prob := validateBoardDimensions(out)
	if prob != nil {
		return uiprotocol.BoardDimensions{}
	}
	return norm
}

func preserveHardExclusionDimension(dims uiprotocol.BoardDimensions) uiprotocol.BoardDimensions {
	if dims.Stage == "aftersales" {
		return uiprotocol.BoardDimensions{Stage: "aftersales"}
	}
	return uiprotocol.BoardDimensions{}
}

// chatGoalDimensionsMixScenes 仅依据 selection.DefaultTaxonomy 既有词表层级判断合法维度是否跨场景混用
// （编程、客服销售与系统文件检索互不混用），不进行任何自然语言判断。
func chatGoalDimensionsMixScenes(tax *recall.Taxonomy, dims uiprotocol.BoardDimensions) bool {
	hasCoding := false
	hasCustomerService := false
	hasSearch := false

	if dims.Deliverable != "" {
		switch {
		case taxonomyUnder(tax, "deliverable", dims.Deliverable, "code_artifact"):
			hasCoding = true
		case taxonomyUnder(tax, "deliverable", dims.Deliverable, "reply_artifact"):
			hasCustomerService = true
		case dims.Deliverable == "search_snippet":
			hasSearch = true
		}
	}
	if dims.Intent != "" {
		switch {
		case taxonomyUnder(tax, "intent", dims.Intent, "develop"):
			hasCoding = true
		case taxonomyUnder(tax, "intent", dims.Intent, "consult"):
			hasCustomerService = true
		case taxonomyUnder(tax, "intent", dims.Intent, "lookup"):
			hasSearch = true
		}
	}
	if dims.Stage != "" && taxonomyUnder(tax, "stage", dims.Stage, "sales_stage") {
		hasCustomerService = true
	}
	if dims.DomainObject != "" && taxonomyUnder(tax, "domain_object", dims.DomainObject, "apparel") {
		hasCustomerService = true
	}

	scenes := 0
	if hasCoding {
		scenes++
	}
	if hasCustomerService {
		scenes++
	}
	if hasSearch {
		scenes++
	}
	return scenes > 1
}

func taxonomyUnder(tax *recall.Taxonomy, dim, node, ancestor string) bool {
	depth, _, err := tax.AncestorDepth(dim, node, ancestor)
	return err == nil && depth >= 0
}
