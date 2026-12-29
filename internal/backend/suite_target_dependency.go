package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"path"
	"strings"
	"unicode/utf8"

	"teda/internal/resource"
	"teda/internal/suitebilling"
)

// verifyBusinessSuiteDependencies keeps the native profession entry and separately verifies
// read-only industry entries for a registered external presales release.
func verifyBusinessSuiteDependencies(ctx context.Context, resources *resource.Service, caller resource.Caller,
	req resource.SuiteResolveRequest, resolved *resource.SuiteResolution, native resource.Ref, allowIndustry bool,
) (resource.SuiteResolvedDependency, string, error) {
	profession, industry, err := businessSuiteDependencyRefs(resolved, native, allowIndustry)
	if err != nil {
		return profession, "", err
	}
	req.Pin = &resolved.Pin
	for _, dep := range industry {
		ref := dep.Ref
		content, err := resources.FetchSuiteDependency(ctx, caller, req, resource.FetchRequest{Ref: ref, ExpectedDigest: ref.SHA256})
		if err != nil {
			return profession, "", err
		}
		if content.Ref != ref || content.SHA256 != ref.SHA256 {
			return profession, "", resource.ErrDigestMismatch
		}
		if !utf8.Valid(content.Content) || bytes.IndexByte(content.Content, 0) >= 0 {
			return profession, "", resource.ErrForbidden
		}
	}
	if len(industry) == 0 {
		return profession, "", nil
	}
	raw, err := json.Marshal(industry)
	if err != nil {
		return profession, "", err
	}
	return profession, suitebilling.Digest(raw), nil
}

func businessSuiteDependencyRefs(resolved *resource.SuiteResolution, native resource.Ref, allowIndustry bool,
) (resource.SuiteResolvedDependency, []resource.SuiteResolvedDependency, error) {
	var profession resource.SuiteResolvedDependency
	var industry []resource.SuiteResolvedDependency
	if len(resolved.Dependencies) != len(resolved.Manifest.Requires) {
		return profession, nil, resource.ErrDigestMismatch
	}
	for i, dep := range resolved.Dependencies {
		declared := resolved.Manifest.Requires[i]
		ref := dep.Ref
		if dep.Kind != declared.Kind || dep.Entry != declared.Entry ||
			ref.Source != declared.Source || ref.PackageID != declared.Package || ref.Revision != declared.Revision {
			return profession, nil, resource.ErrDigestMismatch
		}
		switch dep.Kind {
		case "profession":
			if profession.Ref != (resource.Ref{}) || dep.Entry != "document" || ref != native ||
				(allowIndustry && declared.SHA256 != ref.SHA256) {
				return profession, nil, resource.ErrDigestMismatch
			}
			profession = dep
		case "industry":
			if !allowIndustry {
				return profession, nil, resource.ErrForbidden
			}
			if !validPresalesRegistrySHA(declared.SHA256) || declared.SHA256 != ref.SHA256 {
				return profession, nil, resource.ErrDigestMismatch
			}
			ext := strings.ToLower(path.Ext(ref.RelPath))
			if ext != ".md" && ext != ".txt" {
				return profession, nil, resource.ErrForbidden
			}
			industry = append(industry, dep)
		default:
			return profession, nil, resource.ErrForbidden
		}
	}
	if profession.Ref == (resource.Ref{}) {
		return profession, nil, resource.ErrDigestMismatch
	}
	return profession, industry, nil
}
