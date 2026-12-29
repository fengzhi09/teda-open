package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	rolesamples "teda/draft/design/role-samples"
	"teda/internal/filelock"
	"teda/internal/privatepath"
	"teda/internal/uiprotocol"
)

const (
	maxProfessionBytes    = 32 << 10
	maxProfessionLedger   = 2 << 20
	maxProfessionVersions = 256
)

type professionBinding struct {
	Version    uiprotocol.ProfessionVersion `json:"version"`
	Model      string                       `json:"model"`
	Generation uint64                       `json:"generation"`
}

// Metadata and bindings change together. Only an explicit version read, a trial
// or an admitted L3 turn opens a content file.
type professionCatalog struct {
	MCPGrants   map[string]mcpRoleGrant                    `json:"mcp_grants,omitempty"`
	MCPReceipts map[string]uiprotocol.ProfessionMCPReceipt `json:"mcp_receipts,omitempty"`
	Imports     []bspImportRecord                          `json:"imports,omitempty"`
	LastImport  *uiprotocol.BSPImportReceipt               `json:"last_import,omitempty"`
	Scope       string                                     `json:"scope"`
	Revision    uint64                                     `json:"revision"`
	Versions    []uiprotocol.ProfessionVersion             `json:"versions"`
	Bindings    map[string]professionBinding               `json:"bindings"`
	LastUsed    map[string]uiprotocol.ProfessionVersion    `json:"last_used"`
	Commands    map[string]string                          `json:"commands"`
}

func professionSHA(text string) string {
	hash := sha256.Sum256([]byte(text))
	return hex.EncodeToString(hash[:])
}

func initialProfessionCatalog(scope string) professionCatalog {
	return professionCatalog{
		Scope: scope, Revision: 1,
		Versions: []uiprotocol.ProfessionVersion{
			{PackageID: "presales", Name: "售前接待", Version: 1, Source: "SOUL.md", SHA256: professionSHA(rolesamples.Presales), CreatedAt: "2026-12-29T13:46:00+08:00"},
			{PackageID: "delivery-review", Name: "软件交付复核", Version: 1, Source: "SOUL.md", SHA256: professionSHA(rolesamples.DeliveryReview), CreatedAt: "2026-12-29T13:46:00+08:00"},
		},
		Bindings: make(map[string]professionBinding), LastUsed: make(map[string]uiprotocol.ProfessionVersion),
		Commands: make(map[string]string),
	}
}

func (c *professionCatalog) find(id, digest string) *uiprotocol.ProfessionVersion {
	for i, v := range c.Versions {
		if (id == "" || id == v.PackageID) && v.SHA256 == digest {
			return &c.Versions[i]
		}
	}
	return nil
}

func validProfessionText(text string) bool {
	return strings.TrimSpace(text) != "" && len(text) <= maxProfessionBytes && utf8.ValidString(text) &&
		!strings.ContainsRune(text, utf8.RuneError) &&
		!strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\r' && r != '\n' && r != '\t' }) &&
		redactChatHistoryText(text) == text
}

func validProfessionName(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && utf8.RuneCountInString(name) <= 80 &&
		!strings.ContainsAny(name, "/\\:\uFFFD") && !strings.ContainsFunc(name, unicode.IsControl) &&
		redactChatHistoryText(name) == name
}

func privateProfessionDir(dir string, create bool) error {
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil
	}
	if err != nil || !fi.IsDir() || !privatepath.Owned(dir, fi) {
		return os.ErrPermission
	}
	return nil
}

// Only the host state root may supply the catalog. The workspace and its files
// are untrusted, including projects with a prepopulated .teda directory.
func (s *Service) professionDirectory(create bool) (string, error) {
	root, err := filepath.Abs(s.boardStateBaseDir())
	if err != nil {
		return "", err
	}
	project := cleanRealPath(s.cfg.Workspace)
	if projectRefPathWithin(project, root) {
		return "", os.ErrPermission
	}
	if create {
		if err := os.MkdirAll(root, 0700); err != nil {
			return "", err
		}
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if projectRefPathWithin(project, real) {
		return "", os.ErrPermission
	}
	scope := professionSHA(s.presalesSubject() + "\x00" + project)
	dir := filepath.Join(real, "professions")
	if err := privateProfessionDir(dir, create); err != nil {
		return "", err
	}
	dir = filepath.Join(dir, scope)
	return dir, privateProfessionDir(dir, create)
}

func readProfessionFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !privatepath.Owned(path, info) || info.Size() > limit {
		return nil, os.ErrPermission
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return nil, os.ErrPermission
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, os.ErrInvalid
	}
	return data, nil
}

func readProfessionCatalog(dir string) (professionCatalog, error) {
	scope := filepath.Base(dir)
	b, err := readProfessionFile(filepath.Join(dir, "catalog.json"), maxProfessionLedger)
	if errors.Is(err, os.ErrNotExist) {
		return initialProfessionCatalog(scope), nil
	}
	var c professionCatalog
	if err != nil || uiprotocol.DecodeStrict(b, &c) != nil || c.Scope != scope || c.Revision == 0 ||
		c.Bindings == nil || c.LastUsed == nil || c.Commands == nil || len(c.Versions) < 2 || len(c.Versions) > maxProfessionVersions {
		return c, os.ErrInvalid
	}
	for _, v := range c.Versions {
		if len(v.SHA256) != 64 || !optimizationDigestPattern.MatchString(v.SHA256) || v.Version == 0 ||
			!validProfessionName(v.Name) || !validProfessionName(v.Source) {
			return c, os.ErrInvalid
		}
	}
	for _, b := range c.Bindings {
		if v := c.find(b.Version.PackageID, b.Version.SHA256); v == nil || *v != b.Version || b.Generation > c.Revision {
			return c, os.ErrInvalid
		}
	}
	return c, nil
}

func readProfessionText(dir string, v uiprotocol.ProfessionVersion) (string, error) {
	for _, sample := range []string{rolesamples.Presales, rolesamples.DeliveryReview} {
		if professionSHA(sample) == v.SHA256 {
			return sample, nil
		}
	}
	if !optimizationDigestPattern.MatchString(v.SHA256) {
		return "", os.ErrInvalid
	}
	b, err := readProfessionFile(filepath.Join(dir, v.SHA256+".md"), maxProfessionBytes)
	if err != nil || !validProfessionText(string(b)) || professionSHA(string(b)) != v.SHA256 {
		return "", os.ErrInvalid
	}
	return string(b), nil
}

func storeProfessionText(dir, text string) error {
	file := professionSHA(text) + ".md"
	data, err := readProfessionFile(filepath.Join(dir, file), maxProfessionBytes)
	if errors.Is(err, os.ErrNotExist) {
		return writeChatHistoryAtomic(dir, file, []byte(text))
	}
	if err != nil || string(data) != text {
		return os.ErrInvalid
	}
	return nil
}

func professionStoreProblem() *uiprotocol.Problem {
	return problem(uiprotocol.CodeInvalidState, "职业包私有记录、目录权限或正文摘要无法核对。请检查本机状态目录与原始文件。", false)
}

func writeProfessionCatalog(dir string, c professionCatalog) *uiprotocol.Problem {
	if c.Revision == 2 {
		for _, sample := range []string{rolesamples.Presales, rolesamples.DeliveryReview} {
			if err := storeProfessionText(dir, sample); err != nil {
				return professionStoreProblem()
			}
		}
	}
	data, err := json.Marshal(c)
	if err != nil || len(data) > maxProfessionLedger || writeChatHistoryAtomic(dir, "catalog.json", data) != nil {
		return professionStoreProblem()
	}
	return nil
}

func lockProfessionCatalog(ctx context.Context, dir string) (*filelock.Lock, *uiprotocol.Problem) {
	l, err := filelock.AcquireExclusive(ctx, filepath.Join(dir, "catalog.lock"))
	if err != nil {
		return nil, mapError(ctx, err, "无法锁定职业包目录。")
	}
	return l, nil
}
