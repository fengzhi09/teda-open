package resource

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

type scannedFile struct {
	RelPath  string
	Data     []byte
	ByteSize int64
	SHA256   string
}

type parsedPackage struct {
	Manifest       Manifest
	ManifestDigest string
	Files          []scannedFile
	FileMap        map[string]scannedFile
	Sections       []SectionMeta
	Assets         []AssetMeta
	Warnings       []string
	Entries        map[string]scannedFile
	Suites         []parsedSuite
}

var (
	reScriptBlock = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`)
	reStyleBlock  = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style>`)
	reHTMLHeading = regexp.MustCompile(`(?is)<h([1-3])\b[^>]*>(.*?)</h[1-3]>`)
	reHTMLTag     = regexp.MustCompile(`(?s)<[^>]+>`)
	reMultiSpace  = regexp.MustCompile(`[ \t]+`)

	assetKinds = map[string]string{
		".png": "image", ".jpg": "image", ".jpeg": "image", ".webp": "image", ".gif": "image", ".svg": "image",
		".css": "style", ".js": "script-static", ".mjs": "script-static",
		".json": "data", ".yaml": "data", ".yml": "data",
		".html": "html", ".htm": "html", ".md": "markdown",
	}
	contentTypes = map[string]string{
		".md": "text/markdown; charset=utf-8", ".html": "text/plain; charset=utf-8", ".htm": "text/plain; charset=utf-8",
		".json": "application/json; charset=utf-8", ".yaml": "application/yaml; charset=utf-8", ".yml": "application/yaml; charset=utf-8",
		".css": "text/css; charset=utf-8", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".svg": "image/svg+xml",
	}
)

func validateIdentifier(name, field string) error {
	if name == "" || len(name) > 128 {
		return fmt.Errorf("%w: %s 不能为空且长度不超过 128", ErrInvalidManifest, field)
	}
	if (name == "." || strings.Contains(name, "..")) || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("%w: %s 包含非法路径字符", ErrPathUnsafe, field)
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: %s 不能包含空白或控制字符", ErrInvalidManifest, field)
		}
	}
	return nil
}

// cleanRelPath 校验并规范化包内相对路径，禁止绝对路径、反斜杠与越界。
func cleanRelPath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: 相对路径为空", ErrPathUnsafe)
	}
	if strings.Contains(raw, `\`) || strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: 禁止绝对路径或反斜杠: %s", ErrPathUnsafe, raw)
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: 路径越界: %s", ErrPathUnsafe, raw)
	}
	return cleaned, nil
}

// lstatNoSymlinkInChain 检查 root 之下目标相对路径的每一级都不是符号链接，并返回末级 FileInfo。
func lstatNoSymlinkInChain(root, rel string) (os.FileInfo, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: 根目录不能是符号链接", ErrPathUnsafe)
	}
	if rel == "" || rel == "." {
		return info, nil
	}
	cur := root
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: 禁止符号链接: %s", ErrPathUnsafe, rel)
		}
		info = fi
	}
	return info, nil
}

func ensureNoSymlinkInChain(root, rel string) error {
	_, err := lstatNoSymlinkInChain(root, rel)
	return err
}

// verifyTrustedImportDir 确认 srcDir 位于预登记的可信根目录内，且无符号链接逃逸。
func verifyTrustedImportDir(srcDir string, trustedRoots []string) (string, error) {
	if len(trustedRoots) == 0 {
		return "", fmt.Errorf("%w: 未配置任何可信导入根目录", ErrUntrustedRoot)
	}
	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrPathUnsafe, err)
	}
	fi, err := os.Lstat(absSrc)
	if err != nil {
		return "", fmt.Errorf("%w: 无法访问源目录: %v", ErrNotFound, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: 导入目录不能是符号链接", ErrPathUnsafe)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%w: 导入源必须是目录", ErrInvalidManifest)
	}
	realSrc, err := filepath.EvalSymlinks(absSrc)
	if err != nil {
		return "", fmt.Errorf("%w: 解析源目录失败: %v", ErrPathUnsafe, err)
	}
	for _, root := range trustedRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(absRoot)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, realSrc)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			if err := ensureNoSymlinkInChain(realRoot, rel); err != nil {
				return "", err
			}
			return realSrc, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrUntrustedRoot, srcDir)
}

func newScannedFile(rel string, data []byte) scannedFile {
	return scannedFile{
		RelPath:  rel,
		Data:     data,
		ByteSize: int64(len(data)),
		SHA256:   sha256Hex(data),
	}
}

func scanPackageFromDisk(dir string) (*parsedPackage, error) {
	var files []scannedFile
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || p == dir {
			return walkErr
		}
		relOS, relErr := filepath.Rel(dir, p)
		relLabel := filepath.Base(p)
		if relErr == nil {
			relLabel = filepath.ToSlash(relOS)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: 包内包含符号链接: %s", ErrPathUnsafe, relLabel)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: 包内包含符号链接: %s", ErrPathUnsafe, relLabel)
		}
		if d.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: 仅允许普通文件: %s", ErrPathUnsafe, relLabel)
		}
		if relErr != nil {
			return relErr
		}
		rel, err := cleanRelPath(relLabel)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files = append(files, newScannedFile(rel, data))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return buildParsedPackage(files)
}

// PackageDigest calculates the same digest used when registering a package.
func PackageDigest(fsys fs.FS) (string, error) {
	pkg, err := scanPackageFromFS(fsys, ".")
	if err != nil {
		return "", err
	}
	return pkg.ManifestDigest, nil
}

func scanPackageFromFS(fsys fs.FS, subDir string) (*parsedPackage, error) {
	if fsys == nil {
		return nil, fmt.Errorf("%w: fs.FS 不能为空", ErrInvalidArgument)
	}
	targetFS := fsys
	if subDir != "" && subDir != "." {
		cleaned, err := cleanRelPath(subDir)
		if err != nil {
			return nil, err
		}
		sub, err := fs.Sub(fsys, cleaned)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrNotFound, err)
		}
		targetFS = sub
	}
	var files []scannedFile
	err := fs.WalkDir(targetFS, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || p == "." {
			return walkErr
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: 包内包含符号链接: %s", ErrPathUnsafe, p)
		}
		if d.IsDir() {
			return nil
		}
		rel, err := cleanRelPath(p)
		if err != nil {
			return err
		}
		data, err := fs.ReadFile(targetFS, p)
		if err != nil {
			return err
		}
		files = append(files, newScannedFile(rel, data))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return buildParsedPackage(files)
}

func buildParsedPackage(files []scannedFile) (*parsedPackage, error) {
	slices.SortFunc(files, func(a, b scannedFile) int { return cmp.Compare(a.RelPath, b.RelPath) })
	fileMap := make(map[string]scannedFile, len(files))
	for _, f := range files {
		if _, dup := fileMap[f.RelPath]; dup {
			return nil, fmt.Errorf("%w: 重复文件路径: %s", ErrInvalidManifest, f.RelPath)
		}
		fileMap[f.RelPath] = f
	}
	mfFile, ok := fileMap["resource.yaml"]
	if !ok {
		return nil, fmt.Errorf("%w: 缺少 resource.yaml", ErrInvalidManifest)
	}
	var mf Manifest
	if err := yaml.Unmarshal(mfFile.Data, &mf); err != nil {
		return nil, fmt.Errorf("%w: 解析 resource.yaml 失败: %v", ErrInvalidManifest, err)
	}
	if err := validateIdentifier(mf.ID, "id"); err != nil {
		return nil, err
	}
	if mf.Revision <= 0 {
		return nil, fmt.Errorf("%w: revision 必须大于 0", ErrInvalidManifest)
	}
	if mf.Document == "" && mf.Page == "" && len(mf.SOPs) == 0 && len(mf.Suites) == 0 && len(mf.Entries) == 0 {
		return nil, fmt.Errorf("%w: document、page、sops、suites、entries 至少声明一项", ErrInvalidManifest)
	}

	var sections []SectionMeta
	var warnings []string
	seenSections := make(map[string]struct{})
	indexEntry := func(raw, label string, extract bool) (string, error) {
		p, err := cleanRelPath(raw)
		if err != nil {
			return "", err
		}
		f, exists := fileMap[p]
		if !exists {
			return "", fmt.Errorf("%w: %s不存在: %s", ErrInvalidManifest, label, p)
		}
		if !extract {
			return p, nil
		}
		extracted, w := extractSections(p, f.Data)
		warnings = append(warnings, w...)
		for _, s := range extracted {
			if _, exists := seenSections[s.ID]; exists {
				return "", fmt.Errorf("%w: 章节 ID 重复: %s", ErrInvalidManifest, s.ID)
			}
			seenSections[s.ID] = struct{}{}
			sections = append(sections, s)
		}
		return p, nil
	}

	if mf.Document != "" {
		docPath, err := indexEntry(mf.Document, "document 指向的文件", true)
		if err != nil {
			return nil, err
		}
		mf.Document = docPath
	}
	if mf.Page != "" {
		pagePath, err := cleanRelPath(mf.Page)
		if err != nil {
			return nil, err
		}
		pagePath, err = indexEntry(pagePath, "page 指向的文件", pagePath != mf.Document)
		if err != nil {
			return nil, err
		}
		mf.Page = pagePath
	}

	entries := make(map[string]scannedFile)
	for i := range mf.SOPs {
		sop := &mf.SOPs[i]
		if err := validateIdentifier(sop.ID, "sops.id"); err != nil {
			return nil, err
		}
		if _, dup := entries[sop.ID]; dup {
			return nil, fmt.Errorf("%w: SOP ID 重复: %s", ErrInvalidManifest, sop.ID)
		}
		guidePath, err := indexEntry(sop.Guide, "SOP guide ", true)
		if err != nil {
			return nil, err
		}
		sop.Guide = guidePath
		entries[sop.ID] = fileMap[guidePath]
		if sop.Releases != "" {
			relDir, err := cleanRelPath(strings.TrimSuffix(sop.Releases, "/"))
			if err != nil {
				return nil, err
			}
			sop.Releases = relDir
		}
	}

	for _, entry := range mf.Entries {
		if err := validateIdentifier(entry.ID, "entries.id"); err != nil {
			return nil, err
		}
		if _, dup := entries[entry.ID]; dup {
			return nil, fmt.Errorf("%w: 入口 ID 重复: %s", ErrInvalidManifest, entry.ID)
		}
		p, err := indexEntry(entry.Path, "entries.path ", false)
		if err != nil {
			return nil, err
		}
		entries[entry.ID] = fileMap[p]
	}
	for id, relPath := range map[string]string{"document": mf.Document, "page": mf.Page} {
		if _, exists := entries[id]; !exists && relPath != "" {
			entries[id] = fileMap[relPath]
		}
	}
	suites, err := parseSuites(mf.Suites, fileMap)
	if err != nil {
		return nil, err
	}
	assetMap := make(map[string]AssetMeta)
	makeAsset := func(f scannedFile, kind string) AssetMeta {
		return AssetMeta{RelPath: f.RelPath, Kind: cmp.Or(kind, detectAssetKind(f.RelPath)), ByteSize: f.ByteSize, SHA256: f.SHA256}
	}
	for _, declared := range mf.Assets {
		aPath, err := cleanRelPath(declared.Path)
		if err != nil {
			return nil, err
		}
		f, exists := fileMap[aPath]
		if !exists {
			return nil, fmt.Errorf("%w: 声明的附件不存在: %s", ErrInvalidManifest, aPath)
		}
		if declared.SHA256 != "" && !strings.EqualFold(declared.SHA256, f.SHA256) {
			return nil, fmt.Errorf("%w: 附件 %s 摘要不匹配", ErrDigestMismatch, aPath)
		}
		assetMap[aPath] = makeAsset(f, declared.Type)
	}
	for _, f := range files {
		if strings.HasPrefix(f.RelPath, "assets/") {
			if _, exists := assetMap[f.RelPath]; !exists {
				assetMap[f.RelPath] = makeAsset(f, "")
			}
		}
	}
	assets := make([]AssetMeta, 0, len(assetMap))
	for _, a := range assetMap {
		assets = append(assets, a)
	}
	slices.SortFunc(assets, func(a, b AssetMeta) int { return cmp.Compare(a.RelPath, b.RelPath) })

	if mf.Title == "" {
		if len(sections) > 0 {
			mf.Title = sections[0].Title
		} else {
			mf.Title = mf.ID
		}
	}

	h := sha256.New()
	for _, f := range files {
		_, _ = fmt.Fprintf(h, "%s:%d:%s\n", f.RelPath, f.ByteSize, f.SHA256)
	}
	return &parsedPackage{
		Manifest:       mf,
		ManifestDigest: hex.EncodeToString(h.Sum(nil)),
		Files:          files,
		FileMap:        fileMap,
		Sections:       sections,
		Assets:         assets,
		Warnings:       warnings,
		Entries:        entries,
		Suites:         suites,
	}, nil
}

func extractSections(relPath string, data []byte) ([]SectionMeta, []string) {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".html", ".htm":
		return extractHTMLSections(relPath, data)
	default:
		return extractMarkdownSections(relPath, data), nil
	}
}

func makeSectionMeta(id, title, relPath string, startLine, endLine int, data []byte) SectionMeta {
	return SectionMeta{
		ID:        id,
		Title:     title,
		RelPath:   relPath,
		StartLine: startLine,
		EndLine:   endLine,
		ByteSize:  int64(len(data)),
		SHA256:    sha256Hex(data),
	}
}

func nextSectionID(used map[string]int, relPath, title string) string {
	baseID := sectionID(relPath, title)
	used[baseID]++
	if used[baseID] > 1 {
		return fmt.Sprintf("%s-%d", baseID, used[baseID])
	}
	return baseID
}

func extractMarkdownSections(relPath string, data []byte) []SectionMeta {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	type heading struct {
		title string
		line  int
	}
	var headings []heading
	inFence := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(trimmed, "#") {
			continue
		}
		level := 0
		for level < len(trimmed) && trimmed[level] == '#' {
			level++
		}
		if level >= 1 && level <= 3 && level < len(trimmed) && trimmed[level] == ' ' {
			if title := strings.TrimSpace(trimmed[level+1:]); title != "" {
				headings = append(headings, heading{title: title, line: i + 1})
			}
		}
	}
	if len(headings) == 0 {
		return []SectionMeta{makeSectionMeta(sectionID(relPath, "root"), path.Base(relPath), relPath, 1, len(lines), data)}
	}
	out := make([]SectionMeta, 0, len(headings))
	used := make(map[string]int, len(headings))
	for i, h := range headings {
		end := len(lines)
		if i+1 < len(headings) {
			end = headings[i+1].line - 1
		}
		b := []byte(strings.Join(lines[h.line-1:end], "\n"))
		out = append(out, makeSectionMeta(nextSectionID(used, relPath, h.title), h.title, relPath, h.line, end, b))
	}
	return out
}

// stripHTMLToStaticText 静态提取 HTML 文本，剥离 script/style，绝不执行脚本。
func stripHTMLToStaticText(raw []byte) (string, bool) {
	s := string(raw)
	hadScript := reScriptBlock.MatchString(s)
	s = reScriptBlock.ReplaceAllString(s, "\n")
	s = reStyleBlock.ReplaceAllString(s, "\n")
	s = reHTMLTag.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, l := range lines {
		if t := strings.TrimSpace(reMultiSpace.ReplaceAllString(l, " ")); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return strings.Join(cleaned, "\n"), hadScript
}

type htmlSectionChunk struct {
	Meta SectionMeta
	Text string
}

// splitHTMLSections 静态提取 HTML 章节，剥离 script/style 且绝不执行脚本。
// 按标题标签在清洗后 HTML 中的字节区间切分，支持同一行出现多个标题标签。
func splitHTMLSections(relPath string, raw []byte) ([]htmlSectionChunk, []string) {
	s := string(raw)
	var warnings []string
	if reScriptBlock.MatchString(s) {
		warnings = append(warnings, fmt.Sprintf("%s 包含 <script>，检索与精读仅返回静态内容且不执行脚本", relPath))
	}
	cleaned := strings.ReplaceAll(reStyleBlock.ReplaceAllString(reScriptBlock.ReplaceAllString(s, "\n"), "\n"), "\r\n", "\n")

	locs := reHTMLHeading.FindAllStringSubmatchIndex(cleaned, -1)
	if len(locs) == 0 {
		staticText, _ := stripHTMLToStaticText(raw)
		meta := makeSectionMeta(sectionID(relPath, "html"), path.Base(relPath), relPath, 1, max(1, strings.Count(staticText, "\n")+1), []byte(staticText))
		return []htmlSectionChunk{{Meta: meta, Text: staticText}}, warnings
	}

	out := make([]htmlSectionChunk, 0, len(locs))
	used := make(map[string]int, len(locs))
	for i, loc := range locs {
		startByte := loc[0]
		endByte := len(cleaned)
		if i+1 < len(locs) {
			endByte = locs[i+1][0]
		}
		title := strings.TrimSpace(reHTMLTag.ReplaceAllString(cleaned[loc[4]:loc[5]], ""))
		if title == "" {
			title = fmt.Sprintf("section-%d", i+1)
		}
		chunkText, _ := stripHTMLToStaticText([]byte(cleaned[startByte:endByte]))
		startLine := strings.Count(cleaned[:startByte], "\n") + 1
		endLine := max(startLine, strings.Count(cleaned[:endByte], "\n")+1)
		meta := makeSectionMeta(nextSectionID(used, relPath, title), title, relPath, startLine, endLine, []byte(chunkText))
		out = append(out, htmlSectionChunk{Meta: meta, Text: chunkText})
	}
	return out, warnings
}

func extractHTMLSections(relPath string, data []byte) ([]SectionMeta, []string) {
	chunks, warnings := splitHTMLSections(relPath, data)
	out := make([]SectionMeta, len(chunks))
	for i, c := range chunks {
		out[i] = c.Meta
	}
	return out, warnings
}

func sectionID(relPath, title string) string {
	var b strings.Builder
	base := strings.TrimSuffix(relPath, path.Ext(relPath))
	for _, r := range strings.ToLower(base + ":" + title) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == ':' || r == '-' || r == '_':
			b.WriteRune(r)
		case unicode.IsSpace(r) || r == '/' || r == '.':
			b.WriteRune('-')
		}
	}
	return cmp.Or(strings.Trim(b.String(), "-"), "section")
}

func extOrDefault(relPath string, table map[string]string, fallback string) string {
	if v, ok := table[strings.ToLower(path.Ext(relPath))]; ok {
		return v
	}
	return fallback
}

func detectAssetKind(relPath string) string { return extOrDefault(relPath, assetKinds, "binary") }
func detectContentType(relPath string) string {
	return extOrDefault(relPath, contentTypes, "application/octet-stream")
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
