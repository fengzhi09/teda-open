package resourceapi

import (
	"context"
	"slices"

	"teda/internal/resource"
)

const (
	FuncSuiteList          = "suite.list"
	FuncSuiteInspect       = "suite.inspect"
	FuncSuiteResolve       = "suite.resolve"
	FuncSuiteFetch         = "suite.fetch"
	FuncSuiteInstall       = "suite.admin.install"
	FuncSuiteBinding       = "suite.admin.binding"
	FuncSuiteBind          = "suite.admin.bind"
	ToolSuiteList          = "teda_suite_list"
	ToolSuiteInspect       = "teda_suite_inspect"
	ToolSuiteResolve       = "teda_suite_resolve"
	ToolSuiteFetch         = "teda_suite_fetch"
	ToolSuiteInstall       = "teda_suite_admin_install"
	ToolSuiteBinding       = "teda_suite_admin_binding"
	ToolSuiteBind          = "teda_suite_admin_bind"
	FuncSuiteRevoke        = "suite.admin.revoke_installation"
	FuncSuiteReceipt       = "suite.admin.receipt"
	ToolSuiteRevoke        = "teda_suite_admin_revoke_installation"
	ToolSuiteReceipt       = "teda_suite_admin_receipt"
	FuncSuitePreflight     = "suite.admin.preflight"
	ToolSuitePreflight     = "teda_suite_admin_preflight"
	FuncSuitePreflightBind = "suite.admin.preflight_bind"
	ToolSuitePreflightBind = "teda_suite_admin_preflight_bind"
)

type SuiteListInput struct {
	PublisherID string `json:"publisher_id,omitempty"`
	SuiteID     string `json:"suite_id,omitempty"`
}

type SuiteListOutput struct {
	Suites []resource.SuiteRelease `json:"suites"`
}

type SuiteInspectInput struct {
	Version resource.SuiteVersionRef `json:"version"`
	Source  string                   `json:"source,omitempty"`
}

type SuiteResolveInput struct {
	Capability string `json:"capability"`
}

type SuiteFetchInput struct {
	Capability     string       `json:"capability"`
	Ref            resource.Ref `json:"ref"`
	ExpectedDigest string       `json:"expected_digest,omitempty"`
	MaxBytes       int          `json:"max_bytes,omitempty"`
}

type SuiteInstallInput struct {
	SuiteInspectInput
	ConfigRevision string `json:"config_revision,omitempty"`
	Confirmation   string `json:"confirmation,omitempty"`
}

type SuiteBindInput = resource.SuiteBindingRequest

func suitePackageAccess(b Binding) resource.SuitePackageCheck {
	return func(ref resource.Ref) error {
		if len(b.SuiteRefs) > 0 {
			if !slices.ContainsFunc(b.SuiteRefs, func(allowed resource.Ref) bool {
				return allowed.Source == ref.Source && allowed.PackageID == ref.PackageID && allowed.Revision == ref.Revision
			}) {
				return resource.ErrForbidden
			}
			return nil
		}
		if err := checkPackageAccess(b, ref.Source, ref.PackageID, ref.Revision, "套件资源"); err != nil {
			return resource.ErrForbidden
		}
		return nil
	}
}

func (d *Dispatcher) ListSuites(ctx context.Context, b Binding, in SuiteListInput) (*SuiteListOutput, error) {
	items, err := d.resources.ListSuites(ctx, b.Caller, resource.SuiteListRequest{
		PublisherID: in.PublisherID, SuiteID: in.SuiteID, Allow: suitePackageAccess(b),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	if b.SuitePin != nil {
		items = slices.DeleteFunc(items, func(item resource.SuiteRelease) bool { return item.Version != b.SuitePin.Version })
	}
	return &SuiteListOutput{Suites: items}, nil
}

func (d *Dispatcher) InspectSuite(ctx context.Context, b Binding, in SuiteInspectInput) (*resource.SuiteDetail, error) {
	if b.SuitePin != nil && b.SuitePin.Version != in.Version {
		return nil, wrapError(resource.ErrForbidden)
	}
	res, err := d.resources.InspectSuite(ctx, b.Caller, resource.SuiteInspectRequest{
		Version: in.Version, Source: in.Source, Allow: suitePackageAccess(b),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	res.Terms, err = resource.ReadSuiteTerms(ctx, b.Caller, res.SuiteRelease, d.suiteTerms)
	return res, wrapError(err)
}

func (d *Dispatcher) suiteResolveRequest(b Binding, capability string) resource.SuiteResolveRequest {
	return resource.SuiteResolveRequest{Capability: capability, Pin: b.SuitePin, Allow: suitePackageAccess(b),
		BusinessBindings: b.BusinessBindings, CheckEntitlement: d.suiteEntitlement}
}

func (d *Dispatcher) ResolveSuite(ctx context.Context, b Binding, in SuiteResolveInput) (*resource.SuiteResolution, error) {
	res, err := d.resources.ResolveSuite(ctx, b.Caller, d.suiteResolveRequest(b, in.Capability))
	return res, wrapError(err)
}

func (d *Dispatcher) FetchSuiteDependency(ctx context.Context, b Binding, in SuiteFetchInput) (*FetchOutput, error) {
	maxBytes, err := d.effectiveMaxBytes(b, in.MaxBytes)
	if err != nil {
		return nil, err
	}
	res, err := d.resources.FetchSuiteDependency(ctx, b.Caller, d.suiteResolveRequest(b, in.Capability),
		resource.FetchRequest{Ref: in.Ref, ExpectedDigest: in.ExpectedDigest, MaxBytes: maxBytes})
	if err != nil {
		return nil, wrapError(err)
	}
	return fetchOutput(b, FetchInput{RelPath: res.RelPath}, res), nil
}

func (d *Dispatcher) PreflightSuite(ctx context.Context, b Binding, in SuiteInstallInput) (*resource.SuiteInstallPreview, error) {
	return adminExec(d, b, false, func(caller resource.Caller) (*resource.SuiteInstallPreview, error) {
		out, err := d.resources.PreflightSuiteInstall(ctx, caller, d.suiteInstallRequest(b, in))
		if err != nil {
			return nil, err
		}
		out.Confirmation, err = d.issueSuiteConfirmation(b, out.Change)
		return out, err
	})
}

func (d *Dispatcher) suiteInstallRequest(b Binding, in SuiteInstallInput) resource.SuiteInstallRequest {
	return resource.SuiteInstallRequest{
		SuiteInspectRequest: resource.SuiteInspectRequest{Version: in.Version, Source: in.Source, Allow: suitePackageAccess(b)},
		ConfigRevision:      in.ConfigRevision, CheckEntitlement: d.suiteEntitlement,
		ReadTerms: d.suiteTerms, Review: d.checkSuiteConfirmation(b, in.Confirmation),
	}
}

func (d *Dispatcher) InstallSuite(ctx context.Context, b Binding, in SuiteInstallInput) (*resource.SuiteInstallation, error) {
	return adminExec(d, b, false, func(caller resource.Caller) (*resource.SuiteInstallation, error) {
		return d.resources.InstallSuite(ctx, caller, d.suiteInstallRequest(b, in))
	})
}

func (d *Dispatcher) SuiteBinding(ctx context.Context, b Binding, in SuiteResolveInput) (resource.SuiteBindingState, error) {
	return adminExec(d, b, false, func(caller resource.Caller) (resource.SuiteBindingState, error) {
		return d.resources.GetSuiteBinding(ctx, caller, in.Capability)
	})
}

type SuiteBindPreview struct {
	Change       resource.SuiteChangePlan `json:"change"`
	Confirmation string                   `json:"confirmation,omitempty"`
}

func (d *Dispatcher) bindRequest(b Binding, in SuiteBindInput) resource.SuiteBindingRequest {
	in.SubjectID = b.SubjectID
	in.Allow = suitePackageAccess(b)
	in.CheckEntitlement = d.suiteEntitlement
	in.ReadTerms = d.suiteTerms
	in.Review = d.checkSuiteConfirmation(b, in.Confirmation)
	return in
}

func (d *Dispatcher) PreflightSuiteBind(ctx context.Context, b Binding, in SuiteBindInput) (*SuiteBindPreview, error) {
	return adminExec(d, b, false, func(caller resource.Caller) (*SuiteBindPreview, error) {
		plan, err := d.resources.PreflightSuiteBinding(ctx, caller, d.bindRequest(b, in))
		if err != nil {
			return nil, err
		}
		token, err := d.issueSuiteConfirmation(b, plan)
		return &SuiteBindPreview{Change: plan, Confirmation: token}, err
	})
}

func (d *Dispatcher) BindSuite(ctx context.Context, b Binding, in SuiteBindInput) (*resource.SuiteBindingReceipt, error) {
	return adminExec(d, b, false, func(caller resource.Caller) (*resource.SuiteBindingReceipt, error) {
		return d.resources.ChangeSuiteBinding(ctx, caller, d.bindRequest(b, in))
	})
}

type SuiteRevokeInput struct {
	InstallationID string `json:"installation_id"`
}

type SuiteReceiptInput struct {
	ReceiptID string `json:"receipt_id"`
}

type SuiteRevokeOutput struct {
	InstallationID string `json:"installation_id"`
	Revoked        bool   `json:"revoked"`
}

func (d *Dispatcher) RevokeSuiteInstallation(ctx context.Context, b Binding, in SuiteRevokeInput) (*SuiteRevokeOutput, error) {
	return adminExec(d, b, false, func(caller resource.Caller) (*SuiteRevokeOutput, error) {
		if err := d.resources.RevokeSuiteInstallation(ctx, caller, in.InstallationID); err != nil {
			return nil, err
		}
		return &SuiteRevokeOutput{InstallationID: in.InstallationID, Revoked: true}, nil
	})
}

func (d *Dispatcher) SuiteReceipt(ctx context.Context, b Binding, in SuiteReceiptInput) (*resource.SuiteBindingReceipt, error) {
	return adminExec(d, b, false, func(caller resource.Caller) (*resource.SuiteBindingReceipt, error) {
		return d.resources.GetSuiteBindingReceipt(ctx, caller, in.ReceiptID)
	})
}
