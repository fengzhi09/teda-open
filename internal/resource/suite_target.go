package resource

// SuiteTarget is the host's admitted business selection and its immutable resource references.
type SuiteTarget struct {
	Handler         SuiteVersionRef         `json:"handler,omitzero"`
	Pin             SuitePin                `json:"pin"`
	Scope           Caller                  `json:"scope"`
	Manifest        Ref                     `json:"manifest"`
	PackageDigest   string                  `json:"package_digest"`
	Dependency      SuiteResolvedDependency `json:"dependency"`
	IndustryDigest  string                  `json:"industry_digest,omitempty"`
	Execute         Ref                     `json:"execute"`
	Verify          Ref                     `json:"verify"`
	Stage           string                  `json:"stage"`
	BindingRevision int                     `json:"binding_revision"`
}
