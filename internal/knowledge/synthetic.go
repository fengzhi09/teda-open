package knowledge

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
)

// DefaultCredentialEnv 是示例与文档使用的默认凭据环境变量名。
const DefaultCredentialEnv = "TEDA_RETRIEVAL_TOKEN"

// SyntheticCatalog 返回 init 使用的合成目录：库存 4/5 规则、一条公开证据和一条对另一主体私有的证据。
// 它只是可验证的示例材料，不硬编码任何检索答案。
func SyntheticCatalog() Catalog {
	stockScope := map[string]string{"repository": "repo_stock", "version": "commit_demo_1"}
	ruleText := "库存小于 5 时显示库存提示；库存等于 5 时保持原展示，不显示提示。"
	ruleSource := ruleText + "\n库存大于 5 时同样保持原展示。"
	copyText := "库存提示文案使用「仅剩 N 件」格式，N 为当前可用库存的整数。"
	privateText := "此条目只对 subject_other 可见，用于验证私有条目不会泄漏给其他主体。"
	return Catalog{
		SchemaVersion:          SchemaVersion,
		ReleaseRef:             "release_demo_1",
		IndexRevision:          "index_1",
		GovernanceRevision:     1,
		AuthorizationRevision:  1,
		DeliveryPolicyRevision: 1,
		TaskBindings: []TaskBinding{
			{
				TaskID: "task_stock_card", RequirementID: "req_stock_card", BindingRevision: 1,
				ObjectScope: stockScope, AllowedPurposes: []string{"coding", "audit"},
				VisibleEvidenceRefs: []string{"ev_stock_rule@2:span_1", "ev_stock_copy@1:span_1"},
			},
			{
				TaskID: "task_other", RequirementID: "req_other", BindingRevision: 1,
				ObjectScope: stockScope, AllowedPurposes: []string{"coding"},
				VisibleEvidenceRefs: []string{"ev_private_other@1:span_1"},
			},
		},
		Authorizations: []Authorization{
			{
				TokenEnv: DefaultCredentialEnv, SubjectID: "subject_demo",
				TaskIDs: []string{"task_stock_card"}, Purposes: []string{"coding", "audit"},
				RecipientProfile: "recipient_local_agent",
			},
			{
				TokenEnv: DefaultCredentialEnv + "_OTHER", SubjectID: "subject_other",
				TaskIDs: []string{"task_other"}, Purposes: []string{"coding"},
				RecipientProfile: "recipient_other",
			},
		},
		Entries: []Entry{
			syntheticEntry("ev_stock_rule@2:span_1", "knowledge_stock_rule", 2, "商品卡库存提示边界规则",
				ruleText, ruleSource, map[string][]string{"what": {"库存提示"}, "rule": {"库存边界"}},
				stockScope, nil, nil),
			syntheticEntry("ev_stock_copy@1:span_1", "knowledge_stock_copy", 1, "库存提示文案格式",
				copyText, copyText, map[string][]string{"what": {"库存提示"}, "format": {"文案"}},
				stockScope, nil, nil),
			syntheticEntry("ev_private_other@1:span_1", "knowledge_private_other", 1, "另一主体私有备忘",
				privateText, privateText, map[string][]string{"what": {"私有备忘"}},
				stockScope, []string{"subject_other"}, []string{"recipient_other"}),
		},
	}
}

func syntheticEntry(ref, item string, revision int, title, text, sourceText string,
	tags map[string][]string, scope map[string]string, subjects, recipients []string) Entry {
	return Entry{
		EvidenceRef: ref, ContextItemID: item, Revision: revision, Title: title, Text: text, SourceText: sourceText,
		Tags: tags, RequiredDimensions: []string{}, ObjectScope: scope,
		Source: Source{
			SnapshotRef: "snapshot_" + item + "@" + strconv.Itoa(revision), UpstreamVersion: "upstream_" + item + "_" + strconv.Itoa(revision),
			Locator: "lines:1-1", ContentDigest: Digest([]byte(sourceText)), SpanDigest: Digest([]byte(text)),
		},
		Validation: Validation{
			SourceFaithfulness: "pass", ProfessionalCorrectness: "not_checked",
			TaskApplicability: "pass", RecordRef: "validation_" + item + "_" + strconv.Itoa(revision),
		},
		AllowedSubjects: subjects, AllowedRecipients: recipients,
		FactStatus: "current", Lifecycle: "present", ValidFrom: "2026-01-01T00:00:00+08:00",
	}
}

// MarshalCatalog 序列化目录并返回原文字节。
func MarshalCatalog(catalog Catalog) ([]byte, error) {
	raw, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// InitResult 描述 init 的实际产物。
type InitResult struct {
	CatalogPath        string   `json:"catalog_path"`
	Created            bool     `json:"created"`
	RequiredEnvNames   []string `json:"required_env_names"`
	EntryCount         int      `json:"entry_count"`
	TaskBindingCount   int      `json:"task_binding_count"`
	AuthorizationCount int      `json:"authorization_count"`
}

// InitCatalog 在目录中创建合成 catalog.json，已存在同名文件时不覆盖。
func InitCatalog(dir string) (InitResult, error) {
	if dir == "" {
		return InitResult{}, errors.New("必须提供 --dir")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return InitResult{}, errors.New("无法创建目录")
	}
	catalog := SyntheticCatalog()
	raw, err := MarshalCatalog(catalog)
	if err != nil {
		return InitResult{}, err
	}
	path := filepath.Join(dir, "catalog.json")
	result := InitResult{CatalogPath: path, Created: true, EntryCount: len(catalog.Entries),
		TaskBindingCount: len(catalog.TaskBindings), AuthorizationCount: len(catalog.Authorizations)}
	for _, auth := range catalog.Authorizations {
		result.RequiredEnvNames = append(result.RequiredEnvNames, auth.TokenEnv)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		result.Created = false
		return result, nil
	}
	if err != nil {
		return InitResult{}, errors.New("无法创建 catalog.json")
	}
	defer file.Close()
	if _, err := file.Write(raw); err != nil {
		return InitResult{}, errors.New("写入 catalog.json 失败")
	}
	return result, nil
}
