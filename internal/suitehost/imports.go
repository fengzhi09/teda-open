package suitehost

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"teda/internal/resource"
	"teda/internal/resourceapi"
)

// AddImportAliases records host-verified releases and their exact local package directories.
func AddImportAliases(aliases map[string]resourceapi.ImportSource, roots []string, raw []string, access resource.SuiteAccess) ([]string, error) {
	for _, spec := range raw {
		alias, rest, hasAlias := strings.Cut(spec, "=")
		identity, dir, hasDir := strings.Cut(rest, ":")
		triple, version, hasVersion := strings.Cut(identity, "@")
		parts := strings.Split(triple, "/")
		revision, err := strconv.Atoi(version)
		alias, dir = strings.TrimSpace(alias), strings.TrimSpace(dir)
		if !hasAlias || !hasDir || !hasVersion || alias == "" || dir == "" || len(parts) != 3 ||
			slices.Contains(parts, "") || err != nil || revision <= 0 {
			return nil, errors.New("套件导入别名格式必须为 alias=publisher/source/package@revision:dir")
		}
		if _, exists := aliases[alias]; exists {
			return nil, fmt.Errorf("导入别名 %q 已登记", alias)
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("导入别名 %q 目录非法", alias)
		}
		aliases[alias] = resourceapi.ImportSource{PublisherID: parts[0], Source: parts[1], PackageID: parts[2],
			Revision: revision, Dir: absDir, SuiteAccess: access}
		if !slices.Contains(roots, absDir) {
			roots = append(roots, absDir)
		}
	}
	return roots, nil
}
