package selection

import (
	"fmt"
	"maps"
	"slices"

	"teda/internal/recall"
)

const (
	DualSceneTaxonomyID             = "teda.dual-scene"
	DualSceneTaxonomyVersion        = "0.7"
	DualSceneTaxonomyRevision       = "tax-v2"
	DualSceneLegacyTaxonomyRevision = "tax-v1"

	MeasurementIndependentVerification = "independent_verification"
	MeasurementStructuredResult        = "structured_result"
	MeasurementProcessExitStatus       = "process_exit_status"

	EntryCodingSuite       = "suite:teda/coding"
	EntryCodingExecuteDAG  = "step:teda/coding/dag-execute"
	EntryCodingVerifyDAG   = "step:teda/coding/dag-verify"
	EntryPresalesSuite     = "suite:teda/customer-service"
	EntryPresalesClarify   = "step:teda/customer-service/clarify-ask-user"
	EntryPresalesEvidenceA = "step:teda/customer-service/evidence-store-a"
	EntryPresalesEvidenceB = "step:teda/customer-service/evidence-store-b"
	EntryPresalesDraft     = "step:teda/customer-service/draft-reply"
	EntryPresalesGuideA    = "doc:teda/customer-service/store-a-guide"
	EntrySystemFileSearch  = "tool:teda-mcp/file-search"
)

func treeDim(key, name string, p recall.Perspective, w recall.W5H, nodes ...recall.NodeDef) recall.DimensionDef {
	return recall.DimensionDef{Key: key, Name: name, Perspective: p, W5H: w, Kind: recall.DimensionTree, Nodes: nodes}
}

func nodeDef(key, parent, label string, aliases ...string) recall.NodeDef {
	return recall.NodeDef{Key: key, Parent: parent, Label: label, Aliases: aliases}
}

func condExact(values ...string) recall.DimensionCondition {
	return recall.DimensionCondition{Values: values}
}

func condTree(values ...string) recall.DimensionCondition {
	return recall.DimensionCondition{Values: values, CoverDescendants: true}
}

type entrySpec struct {
	id       string
	kind     string
	revision string
	title    string
	keywords []string
	text     string
	scope    map[string]string
	purposes []string
	ruleID   string
	conds    map[string]recall.DimensionCondition
	excludes map[string][]string
}

func buildCatalogEntries(specs []entrySpec) []recall.Entry {
	out := make([]recall.Entry, 0, len(specs))
	for _, sp := range specs {
		out = append(out, recall.Entry{
			ID:              sp.id,
			Kind:            sp.kind,
			Revision:        sp.revision,
			Title:           sp.title,
			Keywords:        slices.Clone(sp.keywords),
			Text:            sp.text,
			Scope:           maps.Clone(sp.scope),
			AllowedPurposes: slices.Clone(sp.purposes),
			Status:          recall.EntryActive,
			Rules: []recall.ApplicabilityRule{{
				ID:         sp.ruleID,
				Conditions: sp.conds,
				Excludes:   sp.excludes,
			}},
		})
	}
	return out
}

// DefaultTaxonomy 返回内置双场景（编码改动 + 女装售前推荐 + 系统搜索）的合成多维词表。
func DefaultTaxonomy() (*recall.Taxonomy, error) {
	return DualSceneTaxonomyForRevision(DualSceneTaxonomyRevision)
}

// DualSceneTaxonomyForRevision 按原词表读取旧快照，拒绝把未识别修订当作当前版本。
func DualSceneTaxonomyForRevision(revision string) (*recall.Taxonomy, error) {
	ref := recall.TaxonomyRef{ID: DualSceneTaxonomyID, Version: DualSceneTaxonomyVersion, Revision: revision}
	switch revision {
	case DualSceneLegacyTaxonomyRevision:
		ref.Version = "0.5"
	case DualSceneTaxonomyRevision:
	default:
		return nil, fmt.Errorf("%w: 不支持的双场景词表修订 %q", recall.ErrTaxonomyInvalid, revision)
	}
	dims := []recall.DimensionDef{
		treeDim("deliverable", "交付物", recall.PerspectiveScene, recall.W5HWhat,
			nodeDef("artifact", "", "交付产物"),
			nodeDef("code_artifact", "artifact", "代码产物"),
			nodeDef("code_patch", "code_artifact", "代码补丁", "补丁", "reviewable_patch@1"),
			nodeDef("reply_artifact", "artifact", "回复文稿"),
			nodeDef("reviewable_reply", "reply_artifact", "待审回复", "推荐草稿", "recommendation_draft@1"),
			nodeDef("reference_doc", "artifact", "参考资料"),
			nodeDef("search_snippet", "reference_doc", "检索片段"),
		),
		treeDim("domain_object", "对象与商品", recall.PerspectiveScene, recall.W5HWhat,
			nodeDef("software", "", "软件"),
			nodeDef("source_file", "software", "源码文件"),
			nodeDef("apparel", "", "服装"),
			nodeDef("womenswear", "apparel", "女装"),
			nodeDef("skirt", "womenswear", "裙装", "裙子"),
			nodeDef("dress", "skirt", "连衣裙", "通勤裙"),
			nodeDef("workspace", "", "工作区"),
			nodeDef("workspace_file", "workspace", "工作区文件"),
		),
		treeDim("intent", "任务意图", recall.PerspectiveUser, recall.W5HWhy,
			nodeDef("develop", "", "研发"),
			nodeDef("modify_code", "develop", "代码改动", "改代码"),
			nodeDef("consult", "", "客服接待"),
			nodeDef("recommend", "consult", "推荐"),
			nodeDef("pick_style", "recommend", "选款"),
			nodeDef("aftersales_exchange", "consult", "售后换码"),
			nodeDef("lookup", "", "检索"),
			nodeDef("search_files", "lookup", "文件搜索"),
		),
		treeDim("stage", "流程阶段", recall.PerspectiveScene, recall.W5HWhen,
			nodeDef("coding_step", "", "编码步骤"),
			nodeDef("coding_execute", "coding_step", "编码执行"),
			nodeDef("coding_verify", "coding_step", "编码验收"),
			nodeDef("sales_stage", "", "销售阶段"),
			nodeDef("presales", "sales_stage", "售前"),
			nodeDef("aftersales", "sales_stage", "售后"),
			nodeDef("presales_clarify", "presales", "售前澄清"),
			nodeDef("presales_evidence", "presales", "售前取证"),
			nodeDef("presales_draft", "presales", "售前拟稿"),
		),
		treeDim("occasion", "使用场合", recall.PerspectiveUser, recall.W5HWhere,
			nodeDef("work_commute", "", "通勤"),
			nodeDef("banquet", "", "宴会"),
		),
		{Key: "budget", Name: "每件预算", Perspective: recall.PerspectiveUser, W5H: recall.W5HHowMuch, Kind: recall.DimensionScalar},
	}
	if revision == DualSceneTaxonomyRevision {
		dims = append(dims, treeDim(string(recall.W5HHowToMeasure), "如何衡量", recall.PerspectiveScene, recall.W5HHowToMeasure,
			nodeDef(MeasurementIndependentVerification, "", "独立验收"),
			nodeDef(MeasurementStructuredResult, MeasurementIndependentVerification, "结构化验收结果"),
			nodeDef(MeasurementProcessExitStatus, MeasurementIndependentVerification, "受信脚本退出状态"),
		))
	}
	return recall.NewTaxonomy(ref, dims)
}

// CodingSuiteEntries 构造编码套件（teda/coding -> software.change）及其步骤的已归类入口。
func CodingSuiteEntries() []recall.Entry {
	purposes := []string{"coding", "general"}
	suiteScope := map[string]string{SuiteKind: EntryCodingSuite}
	return buildCatalogEntries([]entrySpec{
		{
			id: EntryCodingSuite, kind: SuiteKind, revision: "1", title: "编码改动套件（teda/coding）",
			keywords: []string{"software.change", "coding", "stock.js", "补丁", "代码改动", "库存"},
			text:     "交付可复核代码补丁 reviewable_patch@1，只改已授权源码文件并运行隔离测试",
			purposes: purposes, ruleID: "rule-coding-suite",
			conds: map[string]recall.DimensionCondition{
				"deliverable": condExact("code_patch"),
				"intent":      condTree("modify_code"),
			},
		},
		{
			id: EntryCodingExecuteDAG, kind: "step", revision: "1", title: "编码执行 DAG（coding.execute）",
			keywords: []string{"coding.execute", "修改代码", "补丁", "stock.js", "库存"},
			text:     "按编码执行图在隔离副本中改动目标源码并生成补丁",
			scope:    suiteScope, purposes: purposes, ruleID: "rule-coding-execute",
			conds: map[string]recall.DimensionCondition{"stage": condExact("coding_execute")},
		},
		{
			id: EntryCodingVerifyDAG, kind: "step", revision: "1", title: "编码验收 DAG（coding.verify）",
			keywords: []string{"coding.verify", "回归测试", "补丁核验"},
			text:     "执行隔离副本自动化测试与边界对照用例，核验改动正确性",
			scope:    suiteScope, purposes: purposes, ruleID: "rule-coding-verify",
			conds: map[string]recall.DimensionCondition{"stage": condExact("coding_verify")},
		},
	})
}

// CustomerServiceSuiteEntries 构造女装售前推荐套件（teda/customer-service -> presales.recommend_draft）及步骤入口。
func CustomerServiceSuiteEntries() []recall.Entry {
	purposes := []string{"presales", "general"}
	suiteScope := map[string]string{SuiteKind: EntryPresalesSuite}
	return buildCatalogEntries([]entrySpec{
		{
			id: EntryPresalesSuite, kind: SuiteKind, revision: "2", title: "女装售前推荐套件（teda/customer-service）",
			keywords: []string{"presales.recommend_draft", "女装", "通勤裙", "选款", "库存", "售前推荐", "回复草稿"},
			text:     "为顾客选款并交付待客服复核的推荐草稿 recommendation_draft@1，不自动发送消息",
			purposes: purposes, ruleID: "rule-presales-suite",
			conds: map[string]recall.DimensionCondition{
				"deliverable": condExact("reviewable_reply"),
				"intent":      condTree("pick_style"),
				"stage":       condTree("presales"),
			},
			excludes: map[string][]string{"stage": {"aftersales"}},
		},
		{
			id: EntryPresalesClarify, kind: "step", revision: "2", title: "售前澄清入口（总纲→澄清篇→ask_user）",
			keywords: []string{"ask_user", "预算澄清", "售前总纲", "选款条件"},
			text:     "预算或关键选款条件未知时先向用户追问，不提前查询商品和库存",
			scope:    suiteScope, purposes: purposes, ruleID: "rule-presales-clarify",
			conds: map[string]recall.DimensionCondition{"stage": condExact("presales_clarify")},
		},
		{
			id: EntryPresalesEvidenceA, kind: "tool", revision: "2", title: "A 店名录与库存核验入口",
			keywords: []string{"A店", "商品", "库存", "价格", "通勤裙", "名录"},
			text:     "仅查询已获准 A 店在售商品、价格与库存证据，排除无货与超预算款式",
			scope:    map[string]string{SuiteKind: EntryPresalesSuite, "store": "A"},
			purposes: purposes, ruleID: "rule-presales-evidence-a",
			conds: map[string]recall.DimensionCondition{
				"stage":         condExact("presales_evidence"),
				"domain_object": condTree("womenswear"),
			},
		},
		{
			id: EntryPresalesEvidenceB, kind: "tool", revision: "2", title: "B 店名录与库存核验入口",
			keywords: []string{"B店", "商品", "库存", "价格", "通勤裙", "名录"},
			text:     "仅查询已获准 B 店在售商品、价格与库存证据",
			scope:    map[string]string{SuiteKind: EntryPresalesSuite, "store": "B"},
			purposes: purposes, ruleID: "rule-presales-evidence-b",
			conds: map[string]recall.DimensionCondition{
				"stage":         condExact("presales_evidence"),
				"domain_object": condTree("womenswear"),
			},
		},
		{
			id: EntryPresalesDraft, kind: "step", revision: "2", title: "售前推荐草稿拟稿入口",
			keywords: []string{"推荐草稿", "待审回复", "话术原则"},
			text:     "汇合已核验商品、品牌穿搭指南与售前话术原则，生成待人工复核的推荐草稿",
			scope:    suiteScope, purposes: purposes, ruleID: "rule-presales-draft",
			conds: map[string]recall.DimensionCondition{"stage": condExact("presales_draft")},
		},
		{
			id: EntryPresalesGuideA, kind: "doc", revision: "2", title: "A 店女装通用选款原则",
			keywords: []string{"选款原则", "女装", "通勤裙", "推荐资料"},
			text:     "女装通用选款原则与通勤搭配参考资料，只推荐在售有货款且预算包含上限",
			scope:    map[string]string{"store": "A"}, purposes: purposes, ruleID: "rule-presales-guide-a",
			conds: map[string]recall.DimensionCondition{
				"deliverable":   condTree("reference_doc"),
				"domain_object": condTree("womenswear"),
			},
		},
	})
}

// SystemBuiltinEntries 构造系统基础能力入口（如 teda-mcp 文件搜索）。
func SystemBuiltinEntries() []recall.Entry {
	return buildCatalogEntries([]entrySpec{{
		id: EntrySystemFileSearch, kind: "tool", revision: "1", title: "系统文件搜索（teda-mcp/file-search）",
		keywords: []string{"teda-mcp", "file-search", "文件搜索", "目录", "库存"},
		text:     "在已授权工作区目录内执行只读关键词搜索，不修改文件也不启动编码流程",
		purposes: []string{"system_read", "coding", "general"}, ruleID: "rule-system-file-search",
		conds: map[string]recall.DimensionCondition{
			"deliverable": condExact("search_snippet"),
			"intent":      condExact("search_files"),
		},
	}})
}

// DualSceneCatalog 汇总编码、售前推荐与系统能力入口，供 TUI 与后台统一构造快照。
func DualSceneCatalog() []recall.Entry {
	return dualSceneCatalog(DualSceneTaxonomyRevision)
}

// dualSceneCatalog 在旧快照中保留原规则。Revision 仍是 BSP 自身的修订，规则由词表修订区分。
func dualSceneCatalog(taxonomyRevision string) []recall.Entry {
	coding := CodingSuiteEntries()
	if taxonomyRevision == DualSceneTaxonomyRevision {
		for i := range coding {
			if coding[i].ID == EntryCodingVerifyDAG {
				coding[i].Rules = append(coding[i].Rules, recall.ApplicabilityRule{
					ID:         "rule-coding-independent-measurement",
					Conditions: map[string]recall.DimensionCondition{string(recall.W5HHowToMeasure): condTree(MeasurementIndependentVerification)},
				})
			}
		}
	}
	all := coding
	all = append(all, CustomerServiceSuiteEntries()...)
	all = append(all, SystemBuiltinEntries()...)
	return all
}

// DualSceneSnapshot 用指定授权范围和修订构造快照。未知修订仅保留诊断信息。
func DualSceneSnapshot(id string, rev recall.SnapshotRevision, grant recall.Grant, extra ...recall.Entry) recall.Snapshot {
	switch rev.TaxonomyRevision {
	case "":
		rev.TaxonomyRevision = DualSceneTaxonomyRevision
	case DualSceneLegacyTaxonomyRevision, DualSceneTaxonomyRevision:
	default:
		return recall.Snapshot{Revision: recall.SnapshotRevision{TaxonomyRevision: rev.TaxonomyRevision}}
	}
	entries := append(dualSceneCatalog(rev.TaxonomyRevision), extra...)
	grant.AllowedPurposes = slices.Clone(grant.AllowedPurposes)
	grant.AllowedEntryIDs = slices.Clone(grant.AllowedEntryIDs)
	grant.Scope = maps.Clone(grant.Scope)
	return recall.Snapshot{
		ID:       id,
		Revision: rev,
		Grant:    grant,
		Entries:  entries,
	}
}

// NewDualSceneSelector 便捷构造已绑定内置双场景词表的 Selector 与 recall.Engine。
func NewDualSceneSelector(recallOpts recall.Options, selOpts Options) (*Selector, *recall.Taxonomy, error) {
	return NewDualSceneSelectorForRevision(DualSceneTaxonomyRevision, recallOpts, selOpts)
}

// NewDualSceneSelectorForRevision 读取指定修订的旧索引及决定，不把它升级为当前快照。
func NewDualSceneSelectorForRevision(revision string, recallOpts recall.Options, selOpts Options) (*Selector, *recall.Taxonomy, error) {
	tax, err := DualSceneTaxonomyForRevision(revision)
	if err != nil {
		return nil, nil, err
	}
	re, err := recall.NewEngine(tax, recallOpts)
	if err != nil {
		return nil, nil, err
	}
	sel, err := NewSelector(tax, re, selOpts)
	if err != nil {
		return nil, nil, fmt.Errorf("构造双场景选用器失败: %w", err)
	}
	return sel, tax, nil
}
