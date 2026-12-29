package uiprotocol

// BSPInventory is a read-only view of the Biz Suite Proto for one workspace.
type BSPInventory struct {
	WorkspaceID   string            `json:"workspace_id"`
	CatalogStatus BSPInventoryState `json:"catalog_status"`
	TargetsStatus BSPInventoryState `json:"targets_status"`
	Presets       []BSPRelease      `json:"presets"`
	Releases      []BSPRelease      `json:"releases"`
	Bindings      []BSPBinding      `json:"bindings"`
	Targets       []BSPTarget       `json:"targets"`
	Truncated     bool              `json:"truncated,omitempty"`
}

type BSPInventoryState string

const (
	BSPInventoryAvailable     BSPInventoryState = "available"
	BSPInventoryUninitialized BSPInventoryState = "uninitialized"
	BSPInventoryUnverified    BSPInventoryState = "unverified"
)

type BSPVersion struct {
	PublisherID   string `json:"publisher_id,omitempty"`
	SuiteID       string `json:"suite_id,omitempty"`
	SuiteRevision int    `json:"suite_revision,omitempty"`
	Entry         string `json:"entry,omitempty"`
}

type BSPPackage struct {
	Source          string `json:"source"`
	PackageID       string `json:"package_id"`
	PackageRevision int    `json:"package_revision"`
}

type BSPDependency struct {
	Kind    string     `json:"kind"`
	Entry   string     `json:"entry"`
	Package BSPPackage `json:"package"`
}

type BSPRelease struct {
	BSPVersion
	Scope        string          `json:"scope,omitempty"`
	Name         string          `json:"name,omitempty"`
	Access       string          `json:"access,omitempty"`
	Package      *BSPPackage     `json:"package,omitempty"`
	Industry     string          `json:"industry,omitempty"`
	Profession   string          `json:"profession,omitempty"`
	Dependencies []BSPDependency `json:"dependencies,omitempty"`
	Execution    string          `json:"execution,omitempty"`
	Verification string          `json:"verification,omitempty"`
}

type BSPBindingState string

const (
	BSPBindingFormal     BSPBindingState = "formal"
	BSPBindingTrial      BSPBindingState = "trial"
	BSPBindingUnbound    BSPBindingState = "unbound"
	BSPBindingUnverified BSPBindingState = "unverified"
)

type BSPBinding struct {
	Entry           string            `json:"entry"`
	Scope           string            `json:"scope,omitempty"`
	Status          BSPBindingState   `json:"status"`
	Version         *BSPVersion       `json:"version,omitempty"`
	Package         *BSPPackage       `json:"package,omitempty"`
	BindingRevision int               `json:"binding_revision,omitempty"`
	LastChange      *BSPBindingChange `json:"last_change,omitempty"`
}

type BSPBindingChange struct {
	ReceiptID string `json:"receipt_id"`
	Action    string `json:"action"`
}

type BSPTargetState string

const (
	BSPTargetSelected   BSPTargetState = "selected"
	BSPTargetInUse      BSPTargetState = "in_use"
	BSPTargetHistorical BSPTargetState = "historical"
	BSPTargetUnverified BSPTargetState = "unverified"
)

type BSPTarget struct {
	GoalID          string         `json:"goal_id"`
	GoalRevision    uint64         `json:"goal_revision"`
	RunID           string         `json:"run_id,omitempty"`
	TaskID          string         `json:"task_id,omitempty"`
	Status          BSPTargetState `json:"status"`
	Version         BSPVersion     `json:"version"`
	Package         *BSPPackage    `json:"package,omitempty"`
	Dependency      *BSPDependency `json:"dependency,omitempty"`
	Stage           string         `json:"stage,omitempty"`
	BindingRevision int            `json:"binding_revision,omitempty"`
}
