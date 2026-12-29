package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"teda/internal/builtins"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

// PresalesSuiteRegistration pins one external release to the native read-only presales handler.
type PresalesSuiteRegistration struct {
	WorkspaceID   string                   `json:"workspace_id"`
	StoreID       string                   `json:"store_id"`
	BrandID       string                   `json:"brand_id,omitempty"`
	TeamID        string                   `json:"team_id"`
	Release       resource.SuiteVersionRef `json:"release"`
	Manifest      resource.Ref             `json:"manifest"`
	PackageDigest string                   `json:"package_digest"`
	Handler       resource.SuiteVersionRef `json:"handler"`
	Execute       resource.Ref             `json:"execute"`
	Verify        resource.Ref             `json:"verify"`

	sourcePath   string
	sourceDigest [sha256.Size]byte
}

// LoadPresalesSuiteRegistration reads one operator-owned JSON file in the private billing directory.
func LoadPresalesSuiteRegistration(path, privateDirectory string) (PresalesSuiteRegistration, error) {
	var out PresalesSuiteRegistration
	if !filepath.IsAbs(path) || privateDirectory == "" {
		return out, errors.New("售前委托登记需要账本私有目录内的绝对文件路径")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil || dir != privateDirectory {
		return out, errors.New("售前委托登记须存放在账本私有目录内")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return out, err
	}
	defer root.Close()

	name := filepath.Base(path)
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm()&0o077 != 0 || validateTrustedSecretOwner(before) != nil {
		return out, errors.New("售前委托登记必须是当前属主的私有普通文件")
	}
	f, err := root.Open(name)
	if err != nil {
		return out, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) || after.Mode().Perm()&0o077 != 0 {
		return out, errors.New("售前委托登记文件已变化")
	}
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) > limit || !uniqueRegistrationFields(json.NewDecoder(bytes.NewReader(raw)), 0) ||
		decodeStrictTrustedJSON(raw, &out) != nil {
		return PresalesSuiteRegistration{}, errors.New("售前委托登记 JSON 不合法")
	}
	if err := out.validate(); err != nil {
		return PresalesSuiteRegistration{}, err
	}
	out.sourcePath, out.sourceDigest = filepath.Join(dir, name), sha256.Sum256(raw)
	return out, nil
}

func uniqueRegistrationFields(dec *json.Decoder, depth int) bool {
	if depth > 2 {
		return false
	}
	token, err := dec.Token()
	if err != nil {
		return false
	}
	switch token {
	case json.Delim('{'):
		fields := make(map[string]bool)
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" ||
				fields[name] || !uniqueRegistrationFields(dec, depth+1) {
				return false
			}
			fields[name] = true
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		return false
	default:
		return depth > 0
	}
}

func (reg PresalesSuiteRegistration) validate() error {
	scopeValid := validWorkspaceID(reg.WorkspaceID) && validPresalesRegistryID(reg.StoreID) && validPresalesRegistryID(reg.TeamID) &&
		(reg.BrandID == "" || validPresalesRegistryID(reg.BrandID))
	releaseValid := validPresalesRegistryID(reg.Release.PublisherID) && reg.Release.PublisherID != builtins.PublisherBuiltinID &&
		validPresalesRegistryID(reg.Release.SuiteID) && reg.Release.Revision > 0 && reg.Release.Entry == presalesBillableEntry.Entry
	m := reg.Manifest
	manifestValid := validPresalesRegistryID(m.Source) && m.Source != builtins.SourceBuiltin &&
		validPresalesRegistryID(m.PackageID) && m.Revision > 0 && fs.ValidPath(m.RelPath) && m.RelPath != "." && m.SectionID == "" &&
		validPresalesRegistrySHA(m.SHA256) && validPresalesRegistrySHA(reg.PackageDigest)
	handlerValid := reg.Handler == presalesBillableEntry &&
		validNativePresalesAsset(reg.Execute, "customer-service.md") && validNativePresalesAsset(reg.Verify, presalesSuiteHandler.verify)
	if !scopeValid || !releaseValid || !manifestValid || !handlerValid {
		return errors.New("售前委托登记须固定工作区、店铺、团队、外来发行摘要及原生售前执行和复核引用")
	}
	return nil
}

func validPresalesRegistryID(value string) bool {
	return len(value) > 0 && len(value) <= 128 && value != "." && !strings.Contains(value, "..") &&
		!strings.ContainsAny(value, "/\\") && strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) == -1
}

func validPresalesRegistrySHA(value string) bool {
	b, err := hex.DecodeString(value)
	return err == nil && len(b) == 32 && strings.ToLower(value) == value
}

func validNativePresalesAsset(ref resource.Ref, path string) bool {
	return ref.Source == builtins.SourceBuiltin && ref.PackageID == builtins.PackageCustomerService &&
		ref.Revision == builtins.SuiteCustomerServiceRev && ref.RelPath == path && ref.SectionID == "" &&
		validPresalesRegistrySHA(ref.SHA256)
}

func fixedPresalesDelegationContract(m resource.SuiteManifest) bool {
	effects := []string{"read_granted_sources", "draft_for_review"}
	grants := presalesSuiteHandler.grants
	if m.Output != "recommendation_draft@1" || !sameFixedNames(m.Effects, effects) || !sameFixedNames(m.Bindings, grants) ||
		m.Harness != "" || len(m.Input) != 0 || len(m.AppliesTo) != 0 || len(m.OnMissing) != 0 ||
		len(m.Verify.Evidence) != 0 || len(m.Verify.Checks) != 0 {
		return false
	}
	return true
}

func sameFixedNames(actual, allowed []string) bool {
	if len(actual) != len(allowed) {
		return false
	}
	for _, name := range allowed {
		if !slices.Contains(actual, name) {
			return false
		}
	}
	return true
}

func (reg PresalesSuiteRegistration) caller() resource.Caller {
	return resource.Caller{Role: resource.RoleReader, WorkspaceID: reg.WorkspaceID,
		StoreID: reg.StoreID, BrandID: reg.BrandID, TeamID: reg.TeamID}
}

func (cfg *Config) validatePresalesRegistrations(workspace string) error {
	all := slices.Clone(cfg.PresalesSuiteRegistrations)
	if cfg.PresalesSuiteRegistration != nil {
		all = append(all, *cfg.PresalesSuiteRegistration)
	}
	if len(all) == 0 {
		return nil
	}
	if cfg.SuiteBilling == nil || len(cfg.AllowFiles) != 0 {
		return errors.New("售前委托登记需要当前工作区的受信账本及正式后台")
	}
	type key struct {
		caller  resource.Caller
		release resource.SuiteVersionRef
	}
	type fixedRelease struct {
		manifest, execute, verify resource.Ref
		digest                    string
	}
	scopes := make(map[key]bool, len(all))
	releases := make(map[resource.SuiteVersionRef]fixedRelease, len(all))
	for _, reg := range all {
		if err := reg.validate(); err != nil {
			return err
		}
		if reg.WorkspaceID != workspace || (reg.sourcePath != "" && filepath.Dir(reg.sourcePath) != cfg.SuiteBilling.Directory()) {
			return errors.New("售前委托登记须属于当前工作区与账本")
		}
		k := key{reg.caller(), reg.Release}
		if scopes[k] {
			return errors.New("同一发行与业务范围存在重复售前委托登记")
		}
		scopes[k] = true
		fixed := fixedRelease{reg.Manifest, reg.Execute, reg.Verify, reg.PackageDigest}
		if existing, ok := releases[reg.Release]; ok && existing != fixed {
			return errors.New("同一售前发行的固定来源、执行或复核内容存在冲突")
		}
		releases[reg.Release] = fixed
	}
	cfg.PresalesSuiteRegistration = nil
	cfg.PresalesSuiteRegistrations = all
	return nil
}

func (s *Service) authorizePresalesDelegate(ctx context.Context, caller resource.Caller, resolved *resource.SuiteResolution) (*PresalesSuiteRegistration, *uiprotocol.Problem) {
	var reg *PresalesSuiteRegistration
	var registeredRelease bool
	for i := range s.cfg.PresalesSuiteRegistrations {
		candidate := &s.cfg.PresalesSuiteRegistrations[i]
		if candidate.Release == resolved.Version {
			registeredRelease = true
			if candidate.caller() == caller {
				reg = candidate
				break
			}
		}
	}
	if reg == nil {
		if registeredRelease {
			return nil, suiteTargetProblem(resource.ErrForbidden)
		}
		return nil, problem(uiprotocol.CodeCapabilityUnavailable, "选定的外来发行没有宿主售前委托登记。", false)
	}
	if s.cfg.SuiteBilling == nil {
		return nil, suiteTargetProblem(resource.ErrForbidden)
	}
	if reg.sourcePath != "" {
		current, err := LoadPresalesSuiteRegistration(reg.sourcePath, s.cfg.SuiteBilling.Directory())
		if err != nil {
			return nil, suiteTargetProblem(resource.ErrForbidden)
		}
		if current != *reg {
			return nil, suiteTargetProblem(resource.ErrDigestMismatch)
		}
	}
	if reg.Manifest != resolved.ManifestRef || reg.PackageDigest != resolved.PackageDigest {
		return nil, suiteTargetProblem(resource.ErrDigestMismatch)
	}
	if !fixedPresalesDelegationContract(resolved.Manifest) {
		return nil, problem(uiprotocol.CodeAccessDenied, "外来发行的输入、依赖、副作用或验收声明超出受信售前委托契约。", false)
	}
	if _, _, err := businessSuiteDependencyRefs(resolved, reg.Execute, true); err != nil {
		return nil, suiteTargetProblem(err)
	}
	if err := s.cfg.SuiteBilling.CheckEntitlement(ctx, caller, reg.Release.SuiteKey); err != nil {
		return nil, suiteTargetProblem(err)
	}
	return reg, nil
}
