package verification

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"teda/internal/patchtext"
)

const (
	candidateExportWebIndex           = "index.html"
	candidateExportWebPackageName     = "export.zip"
	candidateExportWebTemplateVersion = "4.8.stable"
	candidateExportMaxWebBytes        = 256 << 20
	candidateExportMaxWebUnpacked     = 512 << 20
	candidateExportMaxWebEntries      = 4096
)

var candidateExportWebAllowedExt = map[string]bool{
	".html": true, ".htm": true, ".js": true, ".mjs": true, ".wasm": true, ".pck": true,
	".css": true, ".json": true, ".png": true, ".jpg": true, ".jpeg": true, ".webp": true,
	".svg": true, ".ico": true, ".gif": true, ".ogg": true, ".mp3": true, ".wav": true,
	".mp4": true, ".webm": true, ".ttf": true, ".woff": true, ".woff2": true, ".atlas": true, ".bin": true,
}

var candidateExportWebMediaExt = map[string]bool{
	".pck": true, ".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".svg": true,
	".ogg": true, ".mp3": true, ".wav": true, ".mp4": true, ".webm": true, ".ttf": true, ".woff": true, ".woff2": true,
}

type candidateWebOutput struct {
	rel  string
	size int64
}

// candidateExportWebToolchain validates only the fixed Godot 4.8 binary and trusted Web templates.
// Java, Android SDK and signing tools are not required for Web exports.
func (s *Store) candidateExportWebToolchain(root, workspaceRoot string) (candidateExportToolchain, error) {
	if root == "" {
		return candidateExportToolchain{godot: "/usr/local/bin/godot", templates: "/opt/godot/templates"}, nil
	}
	bad := func(msg string) (candidateExportToolchain, error) {
		return candidateExportToolchain{}, fmt.Errorf("%w: %s", ErrInvalid, msg)
	}
	if !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root || strings.ContainsAny(root, " \t:,") || invalidExportRune(root) {
		return bad("toolchain root must be a clean absolute path")
	}
	if s.cfg.Root != "" && (within(s.cfg.Root, root) || within(root, s.cfg.Root)) {
		return bad("toolchain root must be outside verification root")
	}
	if workspaceRoot != "" && (within(workspaceRoot, root) || within(root, workspaceRoot)) {
		return bad("toolchain root must be outside original workspace")
	}
	if fi, err := os.Lstat(root); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return bad("toolchain root must be a real directory")
	}
	entries := []struct {
		rel       string
		dir, exec bool
	}{
		{"bin/godot", false, true},
		{"templates", true, false},
		{"templates/" + candidateExportWebTemplateVersion, true, false},
	}
	for _, c := range entries {
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(c.rel)))
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || (c.dir && !fi.IsDir()) || (!c.dir && (!fi.Mode().IsRegular() || (c.exec && fi.Mode().Perm()&0o111 == 0))) {
			return bad("toolchain entry invalid: " + c.rel)
		}
	}
	return candidateExportToolchain{
		godot:     "/toolchain/bin/godot",
		templates: "/toolchain/templates",
		bundle:    root,
	}, nil
}

// ExportCandidateWeb runs an isolated headless Godot 4.8 Web debug export of a frozen candidate,
// packages only the generated regular Web output into a standard ZIP, and keeps private evidence.
func (s *Store) ExportCandidateWeb(ctx context.Context, req CandidateExportRequest) (CandidateExportResult, error) {
	var zero CandidateExportResult
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if s == nil {
		return zero, fmt.Errorf("%w: nil store", ErrInvalid)
	}
	if !candidateExportImagePattern.MatchString(req.Image) {
		return zero, fmt.Errorf("%w: image must be a local immutable sha256 image id", ErrInvalid)
	}
	if !req.Candidate.BelongsTo(req.Spec) || !candPattern.MatchString(string(req.Candidate.ID)) || !IsSHA256Hex(req.Candidate.PatchDigest) {
		return zero, fmt.Errorf("%w: candidate %s does not belong to run %s", ErrTampered, req.Candidate.ID, req.Spec.Run)
	}
	if len(req.Preset) > candidateExportPresetNameMaxLen || strings.TrimSpace(req.Preset) != req.Preset || invalidExportRune(req.Preset) {
		return zero, exportErr("preset", "preset_name", 0)
	}
	tc, err := s.candidateExportWebToolchain(req.ToolchainRoot, req.Spec.Spec.Workspace.Root)
	if err != nil {
		return zero, err
	}
	if tc.bundle != "" && (s.cfg.Root != "" && (within(s.cfg.Root, tc.bundle) || within(tc.bundle, s.cfg.Root)) ||
		req.Spec.Spec.Workspace.Root != "" && (within(req.Spec.Spec.Workspace.Root, tc.bundle) || within(tc.bundle, req.Spec.Spec.Workspace.Root))) {
		return zero, fmt.Errorf("%w: toolchain bundle must not overlap verification root or original workspace", ErrInvalid)
	}
	runDir, err := s.runDir(req.Spec.Task, req.Spec.Run)
	if err != nil {
		return zero, err
	}
	candDir := filepath.Join(runDir, "candidate")
	base, tree, _, err := s.verifyCandidate(req.Spec, req.Candidate, runDir, candDir)
	if err != nil {
		return zero, err
	}
	for _, p := range changedPaths(base, tree) {
		if !allowed(p, req.Spec.Spec.Verification.AllowedPaths) {
			return zero, fmt.Errorf("%w: candidate path %q outside AllowedPaths", ErrScopeExceeded, p)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, candidateExportTimeout)
	defer cancel()
	b, err := newCandidateExportBuild(runDir)
	if err != nil {
		return zero, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(b.dir)
		}
	}()
	if err := copyTree(ctx, candDir, b.src, s.cfg.MaxFiles, s.cfg.MaxFileBytes, s.cfg.MaxTotalBytes); err != nil {
		return zero, fmt.Errorf("%w: copy frozen candidate: %v", ErrSourceChanged, err)
	}
	copied, err := s.buildManifest(b.src)
	if err != nil {
		return zero, fmt.Errorf("%w: %v", ErrTampered, err)
	}
	if copied.Digest() != tree.Digest() {
		return zero, fmt.Errorf("%w: isolated copy digest differs from frozen candidate", ErrTampered)
	}
	if _, after, _, err := s.verifyCandidate(req.Spec, req.Candidate, runDir, candDir); err != nil || after.Digest() != tree.Digest() {
		return zero, fmt.Errorf("%w: candidate changed during copy", ErrTampered)
	}
	presetPath := filepath.Join(b.src, candidateExportPresetsFile)
	fi, err := os.Lstat(presetPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > candidateExportMaxPresetsBytes {
		return zero, exportErr("preset", "preset_invalid", 0)
	}
	raw, err := os.ReadFile(presetPath)
	if err != nil {
		return zero, exportErr("preset", "preset_invalid", 0)
	}
	if err := verifyPresetBytesDigest(raw, req.ExpectedPresetDigest); err != nil {
		return zero, err
	}
	preset, err := parseWebExportPreset(raw, req.Preset)
	if err != nil {
		return zero, err
	}
	if err := prepareCandidateExportWork(b.work, tc); err != nil {
		return zero, err
	}
	steps := []struct {
		name string
		argv []string
	}{
		{"probe_godot", []string{tc.godot, "--version"}},
		{"import", []string{tc.godot, "--headless", "--path", "/src", "--import"}},
		{"export", []string{tc.godot, "--headless", "--path", "/src", "--export-debug", preset.name, "/out/" + candidateExportWebIndex}},
	}
	var godotVersion string
	var resultSteps []CandidateExportStep
	var logs []candidateExportLog
	for _, st := range steps {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		run := s.runCandidateExportStep(ctx, b, tc, req.Image, st.argv)
		resultSteps = append(resultSteps, CandidateExportStep{st.name, run.ExitCode, run.Truncated})
		logs = append(logs, candidateExportLog{st.name, run.Stdout, run.Stderr})
		if run.Incomplete {
			return zero, exportErr(st.name, "incomplete", run.ExitCode)
		}
		if run.ExitCode != 0 {
			return zero, exportErr(st.name, "nonzero_exit", run.ExitCode)
		}
		if st.name == "probe_godot" {
			v := firstExportLine(run.Stdout)
			if run.Truncated || (v != "4.8" && !strings.HasPrefix(v, "4.8.")) {
				return zero, exportErr(st.name, "version_mismatch", 0)
			}
			godotVersion = v
		}
	}
	finalZip := filepath.Join(b.dir, candidateExportWebPackageName)
	sum, n, err := packageCandidateWebOutput(ctx, b.out, finalZip)
	if err != nil {
		return zero, err
	}
	ev, err := json.MarshalIndent(candidateExportEvidence{preset.name, godotVersion, sum, n, resultSteps, logs}, "", "  ")
	if err != nil {
		return zero, err
	}
	evPath := filepath.Join(b.dir, "evidence.json")
	if err := os.WriteFile(evPath, ev, 0o600); err != nil {
		return zero, err
	}
	_ = os.RemoveAll(b.src)
	_ = os.RemoveAll(b.work)
	_ = os.RemoveAll(b.out)
	keep = true
	return CandidateExportResult{PackagePath: finalZip, Size: n, SHA256: sum, GodotVersion: godotVersion, Preset: preset.name, Steps: resultSteps, EvidencePath: evPath, Cleanup: func() error { return os.RemoveAll(b.dir) }}, nil
}

func collectCandidateWebOutput(root string) ([]candidateWebOutput, error) {
	fi, err := os.Lstat(root)
	if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return nil, exportErr("output", "output_missing", 0)
	}
	var files []candidateWebOutput
	var total int64
	requiredSeen := map[string]bool{
		"index.html": false,
		"index.js":   false,
		"index.wasm": false,
		"index.pck":  false,
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return exportErr("output", "output_unreadable", 0)
		}
		if p == root {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return exportErr("output", "output_invalid", 0)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return exportErr("output", "output_invalid", 0)
		}
		name := filepath.ToSlash(rel)
		if err := patchtext.ValidateRelPath(name); err != nil {
			return exportErr("output", "output_invalid", 0)
		}
		for _, seg := range strings.Split(name, "/") {
			if strings.HasPrefix(seg, ".") {
				return exportErr("output", "output_invalid", 0)
			}
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return exportErr("output", "output_invalid", 0)
		}
		info, err := d.Info()
		if err != nil {
			return exportErr("output", "output_unreadable", 0)
		}
		if info.Size() < 0 {
			return exportErr("output", "output_unreadable", 0)
		}
		if len(files) >= candidateExportMaxWebEntries {
			return exportErr("output", "output_size", 0)
		}
		total += info.Size()
		if total > candidateExportMaxWebUnpacked || info.Size() > candidateExportMaxWebUnpacked {
			return exportErr("output", "output_size", 0)
		}
		ext := strings.ToLower(path.Ext(name))
		if !candidateExportWebAllowedExt[ext] {
			return exportErr("output", "output_invalid", 0)
		}
		if _, required := requiredSeen[name]; required {
			if info.Size() == 0 || (name == candidateExportWebIndex && info.Size() > 8<<20) {
				return exportErr("output", "output_invalid", 0)
			}
			requiredSeen[name] = true
		}
		files = append(files, candidateWebOutput{rel: name, size: info.Size()})
		return nil
	})
	if err != nil {
		if _, ok := err.(*CandidateExportError); ok {
			return nil, err
		}
		return nil, exportErr("output", "output_unreadable", 0)
	}
	if len(files) == 0 || !requiredSeen["index.html"] || !requiredSeen["index.js"] || !requiredSeen["index.wasm"] || !requiredSeen["index.pck"] {
		return nil, exportErr("output", "output_invalid", 0)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files, nil
}

func packageCandidateWebOutput(ctx context.Context, outDir, dst string) (string, int64, error) {
	files, err := collectCandidateWebOutput(outDir)
	if err != nil {
		return "", 0, err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, exportErr("output", "output_unreadable", 0)
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(dst)
		}
	}()
	zw := zip.NewWriter(f)
	for _, item := range files {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		srcPath := filepath.Join(outDir, filepath.FromSlash(item.rel))
		lfi, err := os.Lstat(srcPath)
		if err != nil || !lfi.Mode().IsRegular() || lfi.Mode()&fs.ModeSymlink != 0 || lfi.Size() != item.size {
			return "", 0, exportErr("output", "output_invalid", 0)
		}
		in, err := os.Open(srcPath)
		if err != nil {
			return "", 0, exportErr("output", "output_unreadable", 0)
		}
		hdr := &zip.FileHeader{Name: item.rel, Method: zip.Deflate}
		hdr.Modified = time.Now().UTC()
		hdr.SetMode(0o644)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = in.Close()
			return "", 0, exportErr("output", "output_unreadable", 0)
		}
		n, cpErr := io.Copy(w, io.LimitReader(in, item.size+1))
		closeErr := in.Close()
		if cpErr != nil || closeErr != nil || n != item.size {
			return "", 0, exportErr("output", "output_unreadable", 0)
		}
	}
	if err := zw.Close(); err != nil {
		return "", 0, exportErr("output", "output_unreadable", 0)
	}
	if err := f.Sync(); err != nil {
		return "", 0, exportErr("output", "output_unreadable", 0)
	}
	if err := f.Close(); err != nil {
		return "", 0, exportErr("output", "output_unreadable", 0)
	}
	fi, err := os.Lstat(dst)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&fs.ModeSymlink != 0 || fi.Size() <= 0 || fi.Size() > candidateExportMaxWebBytes {
		return "", 0, exportErr("output", "output_size", 0)
	}
	sum, n, err := hashFile(dst, candidateExportMaxWebBytes)
	if err != nil || n != fi.Size() {
		return "", 0, exportErr("output", "output_unreadable", 0)
	}
	ok = true
	return sum, n, nil
}
