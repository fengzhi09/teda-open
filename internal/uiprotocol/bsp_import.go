package uiprotocol

const (
	FuncBSPImportRead  = "ui.bsp_import.read"
	FuncBSPImportApply = "ui.bsp_import.apply"
)

// BSPImportArgs 的文件仅由网页主动提供，主机来源不接受客户端路径。
type BSPImportArgs struct {
	baseArgs
	ExpectedWorkspaceID       string               `json:"expected_workspace_id"`
	ExpectedBackendInstanceID string               `json:"expected_backend_instance_id"`
	Scan                      bool                 `json:"scan,omitempty"`
	Local                     bool                 `json:"local,omitempty"`
	SuggestIDs                []string             `json:"suggest_ids,omitempty"`
	Suggest                   bool                 `json:"suggest,omitempty"`
	Files                     []BSPImportFile      `json:"files,omitempty"`
	CommandID                 string               `json:"command_id,omitempty"`
	ExpectedRevision          uint64               `json:"expected_revision,omitempty"`
	Confirmed                 bool                 `json:"confirmed,omitempty"`
	Action                    string               `json:"action,omitempty"`
	Selections                []BSPImportSelection `json:"selections,omitempty"`
	RemoveIDs                 []string             `json:"remove_ids,omitempty"`
}
type BSPImportFile struct {
	Name string `json:"name"`
	Text string `json:"text"`
}
type BSPImportSelection struct {
	ID         string `json:"id"`
	SHA256     string `json:"sha256"`
	SuiteID    string `json:"suite_id"`
	Profession string `json:"profession"`
	Replace    bool   `json:"replace,omitempty"`
}
type BSPImportDestination struct {
	SuiteID    string `json:"suite_id"`
	SuiteName  string `json:"suite_name"`
	Profession string `json:"profession"`
	Name       string `json:"name"`
}

// BSPImportItem 预览与已导入项使用同样的最小投影，缺少执行配置和技能正文。
type BSPImportItem struct {
	ID             string   `json:"id"`
	SHA256         string   `json:"sha256"`
	Kind           string   `json:"kind"`
	Name           string   `json:"name"`
	Source         string   `json:"source"`
	Local          bool     `json:"local"`
	Transport      string   `json:"transport,omitempty"`
	EnvKeys        []string `json:"env_keys,omitempty"`
	SuiteID        string   `json:"suite_id,omitempty"`
	Profession     string   `json:"profession,omitempty"`
	Status         string   `json:"status,omitempty"`
	Description    string   `json:"description,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	PackageID      string   `json:"package_id,omitempty"`
	PackageVersion uint64   `json:"package_version,omitempty"`
	Stale          bool     `json:"stale,omitempty"`
}
type BSPImportReceipt struct {
	CommandID string `json:"command_id"`
	Action    string `json:"action"`
	Count     int    `json:"count"`
}
type BSPImportOut struct {
	Base
	WorkspaceID  string                 `json:"workspace_id"`
	Revision     uint64                 `json:"revision"`
	Model        string                 `json:"model,omitempty"`
	Destinations []BSPImportDestination `json:"destinations"`
	Items        []BSPImportItem        `json:"items"`
	Installed    []BSPImportItem        `json:"installed"`
	Warnings     []string               `json:"warnings"`
	Receipt      *BSPImportReceipt      `json:"receipt,omitempty"`
}
