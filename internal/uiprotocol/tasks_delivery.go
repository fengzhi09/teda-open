package uiprotocol

import "slices"

// 独立副本交付复测与有界只读预览的函数名约定（仅在响应视图修订 2 开放，同时接入 /api/func_routes 与受限 /web/api；原生候选导出不开放给普通网页）。
// 所有入参仅携带服务端签发的不透明引用与运行/摘要绑定，绝不接受网页传入任何路径参数。
const (
	FuncTasksDeliveryRetest      = "ui.tasks.delivery.retest"
	FuncTasksDeliveryPreviewList = "ui.tasks.delivery.preview.list"
	FuncTasksDeliveryPreviewRead = "ui.tasks.delivery.preview.read"
)

// TaskDeliveryFunctions 是全部独立副本交付复测、有界只读预览与原生候选导出函数。
// 其中原生候选导出仍只走本机原生受信通道，普通网页不能构建或调用。
var TaskDeliveryFunctions = []string{
	FuncTasksDeliveryRetest,
	FuncTasksDeliveryPreviewList,
	FuncTasksDeliveryPreviewRead,
	FuncTasksCandidateExport,
}

// IsTaskDeliveryFunction 报告函数名是否属于独立副本交付复测、有界只读预览或原生候选导出函数。
func IsTaskDeliveryFunction(name string) bool {
	return slices.Contains(TaskDeliveryFunctions, name)
}

// TaskDeliveryBindingOut 是后端确认的独立副本交付或预览绑定摘要，不含宿主路径。
type TaskDeliveryBindingOut struct {
	TaskID         string `json:"task_id"`
	Run            string `json:"run"`
	CandidateID    string `json:"candidate_id"`
	WorkspaceRef   string `json:"workspace_ref,omitempty"`
	GoalID         string `json:"goal_id,omitempty"`
	GoalRevision   string `json:"goal_revision,omitempty"`
	Baseline       string `json:"baseline,omitempty"`
	BaselineDigest string `json:"baseline_digest"`
	TreeDigest     string `json:"tree_digest"`
	AppliedDigest  string `json:"applied_digest,omitempty"`
	PatchDigest    string `json:"patch_digest"`
	VerifierDigest string `json:"verifier_digest,omitempty"`
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
	ApplyID        string `json:"apply_id,omitempty"`
	CopyKind       string `json:"copy_kind,omitempty"`
	ReadOnly       bool   `json:"read_only"`
}

// TaskDeliveryCheckOut 记录独立副本复测的单项检查结果，不含宿主路径。
type TaskDeliveryCheckOut struct {
	Name      string `json:"name"`
	ExitCode  int    `json:"exit_code"`
	OK        bool   `json:"ok"`
	Reason    string `json:"reason,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Skipped   string `json:"skipped,omitempty"`
}

// TaskDeliveryRetestArgs 是独立副本补丁应用与复测的入参；不接受路径、镜像或命令。
type TaskDeliveryRetestArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id,omitempty"`
	TaskID                    string `json:"task_id"`
	ExpectedRun               string `json:"expected_run"`
	ExpectedCandidateID       string `json:"expected_candidate_id,omitempty"`
	ExpectedPatchDigest       string `json:"expected_patch_digest,omitempty"`
	ExpectedVerifierDigest    string `json:"expected_verifier_digest,omitempty"`
	ExpectedWorkspaceRef      string `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string `json:"expected_goal_id,omitempty"`
	ApplyID                   string `json:"apply_id,omitempty"`
	ReuseFrozenCopy           bool   `json:"reuse_frozen_copy,omitempty"`
	LookupOnly                bool   `json:"lookup_only,omitempty"`
}

// TaskDeliveryRetestOut 是独立副本应用与复测的结构化确认报告。
type TaskDeliveryRetestOut struct {
	Base
	Binding          TaskDeliveryBindingOut `json:"binding"`
	ChangedPaths     []string               `json:"changed_paths"`
	ScopeOK          bool                   `json:"scope_ok"`
	ReusedFrozenCopy bool                   `json:"reused_frozen_copy"`
	SourceUntouched  bool                   `json:"source_untouched"`
	Verdict          string                 `json:"verdict"`
	Reason           string                 `json:"reason,omitempty"`
	ChecksDigest     string                 `json:"checks_digest,omitempty"`
	ReportDigest     string                 `json:"report_digest"`
	Checks           []TaskDeliveryCheckOut `json:"checks"`
	At               string                 `json:"at"`
}

// TaskDeliveryPreviewFileOut 描述独立副本内的单个工程内可预览文件条目（不含宿主路径）。
type TaskDeliveryPreviewFileOut struct {
	FileRef        string `json:"file_ref"`
	RelPath        string `json:"rel_path"`
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256"`
	Changed        bool   `json:"changed"`
	InAllowedScope bool   `json:"in_allowed_scope"`
	Binary         bool   `json:"binary"`
	MediaType      string `json:"media_type"`
	Additions      int    `json:"additions,omitempty"`
	Deletions      int    `json:"deletions,omitempty"`
	AnchorEventSeq uint64 `json:"anchor_event_seq,omitempty"`
}

// TaskDeliveryPreviewListArgs 是列出独立副本可预览文件索引的入参（运行强绑定，无路径字段）。
type TaskDeliveryPreviewListArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id,omitempty"`
	TaskID                    string `json:"task_id"`
	ExpectedRun               string `json:"expected_run"`
	ExpectedCandidateID       string `json:"expected_candidate_id,omitempty"`
	ExpectedPatchDigest       string `json:"expected_patch_digest,omitempty"`
	ExpectedVerifierDigest    string `json:"expected_verifier_digest,omitempty"`
	ExpectedWorkspaceRef      string `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string `json:"expected_goal_id,omitempty"`
	ApplyID                   string `json:"apply_id,omitempty"`
	MaxFiles                  int    `json:"max_files,omitempty"`
}

// TaskDeliveryPreviewListOut 是目标工程独立副本的有界只读文件索引。
type TaskDeliveryPreviewListOut struct {
	Base
	Binding    TaskDeliveryBindingOut       `json:"binding"`
	Files      []TaskDeliveryPreviewFileOut `json:"files"`
	TotalFiles int                          `json:"total_files"`
	Truncated  bool                         `json:"truncated"`
}

// TaskDeliveryPreviewReadArgs 按服务端签发的不透明 file_ref 有界读取独立副本文件内容；
// 严格禁止从网页或客户端传入任何路径字段。
type TaskDeliveryPreviewReadArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id,omitempty"`
	TaskID                    string `json:"task_id"`
	ExpectedRun               string `json:"expected_run"`
	ExpectedCandidateID       string `json:"expected_candidate_id,omitempty"`
	ExpectedPatchDigest       string `json:"expected_patch_digest,omitempty"`
	ExpectedVerifierDigest    string `json:"expected_verifier_digest,omitempty"`
	ExpectedWorkspaceRef      string `json:"expected_workspace_ref,omitempty"`
	ExpectedGoalID            string `json:"expected_goal_id,omitempty"`
	ApplyID                   string `json:"apply_id,omitempty"`
	FileRef                   string `json:"file_ref"`
	Offset                    uint64 `json:"offset"`
	MaxBytes                  int    `json:"max_bytes,omitempty"`
}

// TaskDeliveryPreviewReadOut 是独立副本单个只读文件的有界分页输出。
type TaskDeliveryPreviewReadOut struct {
	Base
	Binding        TaskDeliveryBindingOut     `json:"binding"`
	File           TaskDeliveryPreviewFileOut `json:"file"`
	Data           string                     `json:"data"`
	UnifiedDiff    string                     `json:"unified_diff,omitempty"`
	AnchorEventSeq uint64                     `json:"anchor_event_seq,omitempty"`
	NextOffset     uint64                     `json:"next_offset"`
	EOF            bool                       `json:"eof"`
}

// FuncTasksCandidateDelivery 返回按 task/run/candidate 定位的独立平台构建收据状态（只读）。
const FuncTasksCandidateDelivery = "ui.tasks.delivery.candidate"

// FuncTasksCandidateExport 是仅本机原生受信配置启用的固定 Android 候选导出入口。
const FuncTasksCandidateExport = "ui.tasks.delivery.candidate.export"

const (
	CandidateExportPlatformAndroid = "android"
	CandidateExportPlatformWeb     = "web"
)

// TaskCandidateExportArgs 复用候选只读绑定标识，只增加显式平台（缺省 android）与失败重试开关，不接受路径、镜像、命令、环境或产物。
type TaskCandidateExportArgs struct {
	TaskCandidateDeliveryArgs
	Platform    string `json:"platform,omitempty"`
	RetryFailed bool   `json:"retry_failed,omitempty"`
}

// TaskCandidateExportOut 是导出尝试的安全元数据，不表示试玩或验收通过。
type TaskCandidateExportOut struct {
	Base
	Binding  TaskDeliveryBindingOut    `json:"binding"`
	Android  TaskCandidateArtifactOut  `json:"android"`
	Web      *TaskCandidateArtifactOut `json:"web,omitempty"`
	Platform string                    `json:"platform,omitempty"`
	Status   string                    `json:"status"`
	Detail   string                    `json:"detail,omitempty"`
	Reused   bool                      `json:"reused,omitempty"`
}

// IsNativeOnlyFunction 报告函数是否只允许本机原生受信入口，拒绝浏览器标记与网页会话。
func IsNativeOnlyFunction(name string) bool { return name == FuncTasksCandidateExport }

// 候选取件端点复用受限网页会话，以应用附件 Blob 返回源码 ZIP、独立 APK 或网页 ZIP。
const (
	WebCandidateSourcePath      = "/web/candidate/source"
	WebCandidateAPKPath         = "/web/candidate/apk"
	WebCandidateWebPath         = "/web/candidate/web"
	WebCandidateBindingHeader   = "X-TEDA-Candidate-Binding"
	WebCandidateTreeHeader      = "X-TEDA-Tree-Digest"
	WebCandidatePatchHeader     = "X-TEDA-Patch-Digest"
	WebCandidateAPKSHA256Header = "X-TEDA-APK-SHA256"
	WebCandidateWebSHA256Header = "X-TEDA-Web-SHA256"
	WebCandidateFileNameHeader  = "X-TEDA-File-Name"
)

// WebCandidateDownloadRequest 是受保护任务入口下载源码、APK 或网页 ZIP 的严格绑定入参，不含路径或命令。
type WebCandidateDownloadRequest struct {
	InstanceID             string `json:"instance_id"`
	WorkspaceID            string `json:"workspace_id"`
	TaskID                 string `json:"task_id"`
	ExpectedRun            string `json:"expected_run"`
	ExpectedCandidateID    string `json:"expected_candidate_id"`
	ExpectedPatchDigest    string `json:"expected_patch_digest"`
	ExpectedVerifierDigest string `json:"expected_verifier_digest,omitempty"`
	ExpectedWorkspaceRef   string `json:"expected_workspace_ref"`
	ExpectedGoalID         string `json:"expected_goal_id"`
}

// TaskCandidateDeliveryArgs 是读取独立平台收据状态的入参（运行强绑定，无路径字段）。
type TaskCandidateDeliveryArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	TaskID                    string `json:"task_id"`
	ExpectedRun               string `json:"expected_run"`
	ExpectedCandidateID       string `json:"expected_candidate_id"`
	ExpectedPatchDigest       string `json:"expected_patch_digest"`
	ExpectedVerifierDigest    string `json:"expected_verifier_digest,omitempty"`
	ExpectedWorkspaceRef      string `json:"expected_workspace_ref"`
	ExpectedGoalID            string `json:"expected_goal_id"`
}

// TaskCandidateArtifactOut 是单一平台独立构建收据的只读状态；仅陈述构建事实，不表示试玩通过。
type TaskCandidateArtifactOut struct {
	Status         string `json:"status"`
	StatusLabel    string `json:"status_label"`
	Detail         string `json:"detail,omitempty"`
	FileName       string `json:"file_name,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
	Size           int64  `json:"size,omitempty"`
	ManifestDigest string `json:"manifest_digest,omitempty"`
	BuiltAt        string `json:"built_at,omitempty"`
	GodotVersion   string `json:"godot_version,omitempty"`
	Toolchain      string `json:"toolchain,omitempty"`
	Preset         string `json:"preset,omitempty"`
	ReportRef      string `json:"report_ref,omitempty"`
}

// TaskCandidateDeliveryOut 是各平台独立收据的只读状态；不推进机器或用户决定。
type TaskCandidateDeliveryOut struct {
	Base
	Binding         TaskDeliveryBindingOut   `json:"binding"`
	SourceAvailable bool                     `json:"source_available"`
	Android         TaskCandidateArtifactOut `json:"android"`
	Web             TaskCandidateArtifactOut `json:"web"`
}
