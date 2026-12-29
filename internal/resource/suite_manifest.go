package resource

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	BuiltinSource    = "builtin"
	BuiltinPublisher = "teda"
)

// SuiteKey is the identity shared by a publisher's releases and installations.
type SuiteKey struct {
	PublisherID string `json:"publisher_id" yaml:"publisher"`
	SuiteID     string `json:"suite_id" yaml:"suite_id"`
}

// SuiteAccess is set by the trusted distributor when it registers a release.
type SuiteAccess string

const (
	SuiteAccessPublic   SuiteAccess = "public"
	SuiteAccessEntitled SuiteAccess = "entitled"
)

// SuiteVersionRef identifies an immutable business entry within a suite release.
type SuiteVersionRef struct {
	SuiteKey
	Revision int    `json:"revision"`
	Entry    string `json:"entry"`
}

// SuiteManifest describes one business entry in a suite release.
type SuiteManifest struct {
	SuiteKey  `yaml:",inline"`
	Revision  string            `json:"suite_revision" yaml:"suite_revision"`
	Entry     string            `json:"entry" yaml:"entry"`
	AppliesTo map[string]string `json:"applies_to,omitempty" yaml:"applies_to,omitempty"`
	Requires  []SuiteDependency `json:"requires,omitempty" yaml:"requires,omitempty"`
	Bindings  []string          `json:"bindings,omitempty" yaml:"bindings,omitempty"`
	Input     []string          `json:"input,omitempty" yaml:"input,omitempty"`
	Output    string            `json:"output,omitempty" yaml:"output,omitempty"`
	Effects   []string          `json:"effects,omitempty" yaml:"effects,omitempty"`
	Harness   string            `json:"harness,omitempty" yaml:"harness,omitempty"`
	Verify    SuiteVerification `json:"verify,omitempty" yaml:"verify,omitempty"`
	OnMissing map[string]string `json:"on_missing,omitempty" yaml:"on_missing,omitempty"`
}

// SuiteDependency selects an entry from an exact package revision.
type SuiteDependency struct {
	Kind     string `json:"kind" yaml:"kind"`
	Source   string `json:"source" yaml:"source"`
	Package  string `json:"package_id" yaml:"package"`
	Revision int    `json:"revision" yaml:"revision"`
	Entry    string `json:"entry" yaml:"entry"`
	SHA256   string `json:"sha256,omitempty" yaml:"sha256,omitempty"`
}

// SuiteVerification describes the evidence expected from the business entry.
type SuiteVerification struct {
	Evidence []string `json:"evidence,omitempty" yaml:"evidence,omitempty"`
	Checks   []string `json:"checks,omitempty" yaml:"checks,omitempty"`
}

// ManifestEntry is a named resource entry that is neither the primary document nor a SOP guide.
type ManifestEntry struct {
	ID   string `json:"id" yaml:"id"`
	Path string `json:"path" yaml:"path"`
}

type parsedSuite struct {
	version  SuiteVersionRef
	manifest SuiteManifest
	file     scannedFile
}

func (d SuiteDependency) key() revKey {
	return revKey{source: d.Source, packageID: d.Package, revision: d.Revision}
}

func parseSuite(file scannedFile) (parsedSuite, error) {
	var manifest SuiteManifest
	dec := yaml.NewDecoder(bytes.NewReader(file.Data))
	dec.KnownFields(true)
	if err := dec.Decode(&manifest); err != nil {
		return parsedSuite{}, fmt.Errorf("%w: %s: %v", ErrInvalidManifest, file.RelPath, err)
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); err != io.EOF {
		return parsedSuite{}, fmt.Errorf("%w: %s 必须只有一份 YAML 文档", ErrInvalidManifest, file.RelPath)
	}
	revision, err := strconv.Atoi(manifest.Revision)
	if err != nil || revision <= 0 {
		return parsedSuite{}, fmt.Errorf("%w: %s 的 suite_revision 必须为正整数", ErrInvalidManifest, file.RelPath)
	}
	version := SuiteVersionRef{SuiteKey: manifest.SuiteKey, Revision: revision, Entry: manifest.Entry}
	if err := validateSuiteVersion(version); err != nil {
		return parsedSuite{}, err
	}
	revisions := make(map[[3]string]int)
	for _, dep := range manifest.Requires {
		if err := validatePackageRef(dep.Source, dep.Package); err != nil {
			return parsedSuite{}, err
		}
		if err := validateIdentifier(dep.Entry, "requires.entry"); err != nil {
			return parsedSuite{}, err
		}
		if dep.Revision <= 0 || (dep.SHA256 != "" && !validDigest(dep.SHA256)) {
			return parsedSuite{}, fmt.Errorf("%w: %s 的依赖修订或摘要无效", ErrInvalidManifest, file.RelPath)
		}
		if dep.Kind != "common" && dep.Kind != "industry" && dep.Kind != "profession" {
			return parsedSuite{}, fmt.Errorf("%w: requires.kind 必须为 common、industry 或 profession", ErrInvalidManifest)
		}
		key := [3]string{dep.Source, dep.Package, dep.Entry}
		if oldRevision := revisions[key]; oldRevision != 0 && oldRevision != dep.Revision {
			return parsedSuite{}, fmt.Errorf("%w: %s/%s 的入口 %s 引用不同修订", ErrRevisionConflict, dep.Source, dep.Package, dep.Entry)
		}
		revisions[key] = dep.Revision
	}
	return parsedSuite{version: version, manifest: manifest, file: file}, nil
}

func validateSuiteVersion(ref SuiteVersionRef) error {
	if err := validateIdentifier(ref.PublisherID, "publisher_id"); err != nil {
		return err
	}
	if err := validateIdentifier(ref.SuiteID, "suite_id"); err != nil {
		return err
	}
	if ref.Revision <= 0 {
		return fmt.Errorf("%w: suite revision 必须大于 0", ErrInvalidArgument)
	}
	return validateIdentifier(ref.Entry, "entry")
}

func validDigest(value string) bool {
	return len(value) == 64 && strings.IndexFunc(strings.ToLower(value), func(ch rune) bool {
		return !strings.ContainsRune("0123456789abcdef", ch)
	}) < 0
}

func parseSuites(paths []string, files map[string]scannedFile) ([]parsedSuite, error) {
	suites := make([]parsedSuite, 0, len(paths))
	seen := make(map[SuiteVersionRef]bool, len(paths))
	for _, raw := range paths {
		relPath, err := cleanRelPath(raw)
		if err != nil {
			return nil, err
		}
		file, ok := files[relPath]
		if !ok || relPath == "resource.yaml" {
			return nil, fmt.Errorf("%w: 无效套件清单路径 %s", ErrInvalidManifest, relPath)
		}
		suite, err := parseSuite(file)
		if err != nil {
			return nil, err
		}
		if seen[suite.version] {
			return nil, fmt.Errorf("%w: 重复套件入口 %s", ErrInvalidManifest, suite.version.Entry)
		}
		seen[suite.version] = true
		suites = append(suites, suite)
	}
	return suites, nil
}
