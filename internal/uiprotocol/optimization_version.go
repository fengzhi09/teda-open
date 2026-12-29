package uiprotocol

type OptimizationVersionStatus string

const (
	OptimizationBaselineUnpinned        OptimizationVersionStatus = "baseline_unpinned"
	OptimizationAwaitingCandidate       OptimizationVersionStatus = "awaiting_candidate"
	OptimizationMissingComparableReplay OptimizationVersionStatus = "missing_comparable_replay"
	OptimizationBindingUnverified       OptimizationVersionStatus = "binding_unverified"
)

// OptimizationVersion reports the original release and the current binding for the selected capability.
type OptimizationVersion struct {
	Status          OptimizationVersionStatus `json:"status"`
	Baseline        *BSPVersion               `json:"baseline,omitempty"`
	BaselinePackage *BSPPackage               `json:"baseline_package,omitempty"`
	CurrentBinding  *BSPBinding               `json:"current_binding,omitempty"`
}
