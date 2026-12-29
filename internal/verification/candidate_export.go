package verification

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"teda/internal/runmodel"
)

const (
	candidateExportMaxPresetsBytes  = 256 << 10
	candidateExportPresetNameMaxLen = 128
	candidateExportTimeout          = 20 * time.Minute
	candidateExportMaxAPKBytes      = 256 << 20
	candidateExportNamePrefix       = "teda-candidate-export-"
	candidateExportLabel            = "teda.candidate-export"
	candidateExportIDLabel          = "teda.export"
	candidateExportAPKName          = "export.apk"
	candidateExportDebugAlias       = "androiddebugkey"
	candidateExportDebugPass        = "teda-export-debug"
)

var candidateExportImagePattern = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
var errExportOutputMissing = errors.New("export output missing")
var errExportOutputSize = errors.New("export output size invalid")

// CandidateExportRequest is host-built. Image is an immutable local sha256 image ID; ToolchainRoot
// is an optional host-approved read-only bundle mounted at /toolchain; Preset is exact or empty for the sole Android preset.
type CandidateExportRequest struct {
	Spec                         runmodel.RunSpec
	Candidate                    runmodel.Candidate
	Image, ToolchainRoot, Preset string
	// ExpectedPresetDigest 是已批准沿用基线预设的冻结字节摘要；为空表示预设来自本次批准写集、待冻结解析。
	ExpectedPresetDigest string
}

type CandidateExportStep struct {
	Step      string "json:\"step\""
	ExitCode  int    "json:\"exit_code\""
	Truncated bool   "json:\"truncated,omitempty\""
}

type CandidateExportResult struct {
	APKPath      string                `json:"-"`
	PackagePath  string                `json:"-"`
	Size         int64                 "json:\"size\""
	SHA256       string                "json:\"sha256\""
	GodotVersion string                "json:\"godot_version\""
	Preset       string                "json:\"preset\""
	Steps        []CandidateExportStep "json:\"steps\""
	EvidencePath string                "json:\"-\""
	Cleanup      func() error          "json:\"-\""
}

type CandidateExportError struct {
	Step, Code string
	ExitCode   int
}

func (e *CandidateExportError) Error() string {
	return fmt.Sprintf("candidate export %s failed: %s (exit %d)", e.Step, e.Code, e.ExitCode)
}
func exportErr(step, code string, exit int) error { return &CandidateExportError{step, code, exit} }

type candidateExportToolchain struct{ godot, javaHome, sdk, templates, bundle, apksigner string }
type candidateExportBuild struct{ id, dir, src, work, out string }
type candidateExportLog struct{ Step, Stdout, Stderr string }
type candidateExportEvidence struct {
	Preset, GodotVersion, SHA256 string
	Size                         int64
	Steps                        []CandidateExportStep
	Logs                         []candidateExportLog
}
type candidateExportRun struct {
	ExitCode       int
	Truncated      bool
	Stdout, Stderr string
	Incomplete     bool
}

func (s *Store) candidateExportToolchain(root string) (candidateExportToolchain, error) {
	if root == "" {
		return candidateExportToolchain{godot: "/usr/local/bin/godot", javaHome: "/opt/godot/java", sdk: "/opt/godot/sdk", templates: "/opt/godot/templates", apksigner: "/opt/godot/sdk/build-tools/36.1.0/apksigner"}, nil
	}
	bad := func(msg string) (candidateExportToolchain, error) {
		return candidateExportToolchain{}, fmt.Errorf("%w: %s", ErrInvalid, msg)
	}
	if !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root || strings.ContainsAny(root, " \t:,") || invalidExportRune(root) {
		return bad("toolchain root must be a clean absolute path")
	}
	if s.cfg.Root != "" && within(s.cfg.Root, root) {
		return bad("toolchain root must be outside verification root")
	}
	if fi, err := os.Lstat(root); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return bad("toolchain root must be a real directory")
	}
	entries := []struct {
		rel       string
		dir, exec bool
	}{{"bin/godot", false, true}, {"java", true, false}, {"java/bin/java", false, true}, {"java/bin/keytool", false, true}, {"sdk", true, false}, {"sdk/build-tools/36.1.0/apksigner", false, true}, {"templates", true, false}}
	for _, c := range entries {
		fi, err := os.Lstat(filepath.Join(root, filepath.FromSlash(c.rel)))
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || (c.dir && !fi.IsDir()) || (!c.dir && (!fi.Mode().IsRegular() || (c.exec && fi.Mode().Perm()&0o111 == 0))) {
			return bad("toolchain entry invalid: " + c.rel)
		}
	}
	return candidateExportToolchain{godot: "/toolchain/bin/godot", javaHome: "/toolchain/java", sdk: "/toolchain/sdk", templates: "/toolchain/templates", bundle: root, apksigner: "/toolchain/sdk/build-tools/36.1.0/apksigner"}, nil
}

func newCandidateExportBuild(runDir string) (candidateExportBuild, error) {
	exportDir := filepath.Join(runDir, "export")
	if err := os.MkdirAll(exportDir, 0o700); err != nil {
		return candidateExportBuild{}, err
	}
	if fi, err := os.Lstat(exportDir); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return candidateExportBuild{}, fmt.Errorf("%w: export directory invalid", ErrInvalid)
	}
	id := rand.Text()
	b := candidateExportBuild{id, filepath.Join(exportDir, id), filepath.Join(exportDir, id, "src"), filepath.Join(exportDir, id, "work"), filepath.Join(exportDir, id, "out")}
	if err := os.Mkdir(b.dir, 0o700); err != nil {
		return candidateExportBuild{}, err
	}
	for _, d := range []string{b.src, b.work, b.out} {
		if err := os.Mkdir(d, 0o700); err != nil {
			_ = os.RemoveAll(b.dir)
			return candidateExportBuild{}, err
		}
	}
	return b, nil
}

func prepareCandidateExportWork(work string, tc candidateExportToolchain) error {
	dirs := []string{filepath.Join(work, ".config", "godot"), filepath.Join(work, ".local", "share", "godot"), filepath.Join(work, ".cache")}
	android := tc.sdk != "" || tc.javaHome != ""
	if android {
		dirs = append(dirs, filepath.Join(work, "keys"))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if android {
		settings := "[gd_resource type=\"EditorSettings\" format=3]\n\n[resource]\nexport/android/android_sdk_path = \"" + tc.sdk + "\"\nexport/android/java_sdk_path = \"" + tc.javaHome + "\"\n"
		if err := os.WriteFile(filepath.Join(work, ".config", "godot", "editor_settings-4.8.tres"), []byte(settings), 0o600); err != nil {
			return err
		}
	}
	return os.Symlink(tc.templates, filepath.Join(work, ".local", "share", "godot", "export_templates"))
}

// ExportCandidateAndroid runs an isolated headless Godot 4.8 Android debug export of a frozen candidate.
// The returned APK and private evidence live in a fresh private build directory; the caller owns Cleanup.
func (s *Store) ExportCandidateAndroid(ctx context.Context, req CandidateExportRequest) (CandidateExportResult, error) {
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
	tc, err := s.candidateExportToolchain(req.ToolchainRoot)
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
	preset, err := parseAndroidExportPreset(raw, req.Preset)
	if err != nil {
		return zero, err
	}
	if err := prepareCandidateExportWork(b.work, tc); err != nil {
		return zero, err
	}
	keytool := tc.javaHome + "/bin/keytool"
	steps := []struct {
		name string
		argv []string
	}{
		{"probe_godot", []string{tc.godot, "--version"}},
		{"keystore", []string{
			keytool, "-genkeypair",
			"-keystore", "/work/keys/debug.keystore",
			"-storetype", "PKCS12",
			"-alias", candidateExportDebugAlias,
			"-keyalg", "RSA", "-keysize", "2048", "-validity", "10000",
			"-storepass", candidateExportDebugPass,
			"-keypass", candidateExportDebugPass,
			"-dname", "CN=Android Debug,O=Android,C=US",
		}},
		{"import", []string{tc.godot, "--headless", "--path", "/src", "--import"}},
		{"export", []string{tc.godot, "--headless", "--path", "/src", "--export-debug", preset.name, "/out/" + candidateExportAPKName}},
		{"verify_apk", []string{tc.apksigner, "verify", "--verbose", "/out/" + candidateExportAPKName}},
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
	apk := filepath.Join(b.out, candidateExportAPKName)
	if err := verifySignedAPK(apk, candidateExportMaxAPKBytes); err != nil {
		code := "output_invalid"
		if errors.Is(err, errExportOutputMissing) {
			code = "output_missing"
		} else if errors.Is(err, errExportOutputSize) {
			code = "output_size"
		}
		return zero, exportErr("output", code, 0)
	}
	sum, n, err := hashFile(apk, candidateExportMaxAPKBytes)
	if err != nil || n <= 0 || n > candidateExportMaxAPKBytes {
		return zero, exportErr("output", "output_unreadable", 0)
	}
	finalAPK := filepath.Join(b.dir, candidateExportAPKName)
	if err := os.Rename(apk, finalAPK); err != nil {
		return zero, exportErr("output", "output_unreadable", 0)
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
	return CandidateExportResult{APKPath: finalAPK, Size: n, SHA256: sum, GodotVersion: godotVersion, Preset: preset.name, Steps: resultSteps, EvidencePath: evPath, Cleanup: func() error { return os.RemoveAll(b.dir) }}, nil
}

func verifySignedAPK(path string, max int64) error {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return errExportOutputMissing
	}
	if fi.Size() <= 0 || fi.Size() > max {
		return errExportOutputSize
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer zr.Close()
	manifest := false
	for _, f := range zr.File {
		if f.Name == "AndroidManifest.xml" {
			manifest = true
		}
	}
	if !manifest {
		return errors.New("APK missing AndroidManifest.xml")
	}
	return nil
}

func (s *Store) runCandidateExportStep(ctx context.Context, b candidateExportBuild, tc candidateExportToolchain, image string, argv []string) candidateExportRun {
	res := candidateExportRun{ExitCode: -1}
	user, id := containerUser(), rand.Text()
	uid, gid := os.Getuid(), os.Getgid()
	if uid < 0 || gid < 0 {
		uid, gid = 1000, 1000
	}
	tmpfs := fmt.Sprintf("/tmp:rw,noexec,nosuid,size=64m,uid=%d,gid=%d", uid, gid)
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if tc.javaHome != "" {
		path += ":" + tc.javaHome + "/bin"
	}
	args := []string{
		"run", "--rm", "--pull", "never",
		"--name", candidateExportNamePrefix + id,
		"--label", candidateExportLabel + "=1",
		"--label", candidateExportIDLabel + "=" + id,
		"--network", "none", "--read-only",
		"--user", user, "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--pids-limit", "256",
		"--memory", "4g", "--memory-swap", "4g", "--cpus", "1",
		"--tmpfs", tmpfs,
		"-v", b.src + ":/src:rw",
		"-v", b.work + ":/work:rw",
		"-v", b.out + ":/out:rw",
	}
	if tc.bundle != "" {
		args = append(args, "-v", tc.bundle+":/toolchain:ro")
	}
	args = append(args,
		"-w", "/src",
		"-e", "HOME=/work",
		"-e", "XDG_CONFIG_HOME=/work/.config",
		"-e", "XDG_DATA_HOME=/work/.local/share",
		"-e", "XDG_CACHE_HOME=/work/.cache",
	)
	if tc.javaHome != "" {
		args = append(args, "-e", "JAVA_HOME="+tc.javaHome)
	}
	if tc.sdk != "" {
		args = append(args, "-e", "ANDROID_HOME="+tc.sdk, "-e", "ANDROID_SDK_ROOT="+tc.sdk)
	}
	args = append(args,
		"-e", "PATH="+path,
		"-e", "LANG=C.UTF-8", "-e", "TZ=UTC",
		"-e", "GODOT_SILENCE_ROOT_WARNING=1",
	)
	if tc.javaHome != "" || tc.apksigner != "" {
		args = append(args,
			"-e", "GODOT_ANDROID_KEYSTORE_DEBUG_PATH=/work/keys/debug.keystore",
			"-e", "GODOT_ANDROID_KEYSTORE_DEBUG_USER="+candidateExportDebugAlias,
			"-e", "GODOT_ANDROID_KEYSTORE_DEBUG_PASSWORD="+candidateExportDebugPass,
		)
	}
	args = append(args, "--entrypoint", argv[0], image)
	args = append(args, argv[1:]...)
	cmd := exec.CommandContext(ctx, s.cfg.Docker, args...)
	limit := s.cfg.MaxOutput
	if limit <= 0 {
		limit = 64 << 10
	}
	outBuf, errBuf := &limitedBuffer{max: limit}, &limitedBuffer{max: limit}
	cmd.Stdout, cmd.Stderr = outBuf, errBuf
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	res.Truncated = outBuf.Truncated || errBuf.Truncated
	res.Stdout, res.Stderr = s.redact(outBuf.buf.String()), s.redact(errBuf.buf.String())
	if ctx.Err() != nil || res.ExitCode < 0 || res.ExitCode >= 125 || (err != nil && res.ExitCode == 0) {
		res.Incomplete = true
		if cmd.Process != nil {
			_ = s.removeCandidateExportContainer(id)
		}
	}
	return res
}

func (s *Store) removeCandidateExportContainer(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, s.cfg.Docker,
		"ps", "-a", "--no-trunc",
		"--filter", "name=^/"+candidateExportNamePrefix+id+"$",
		"--filter", "label="+candidateExportLabel+"=1",
		"--filter", "label="+candidateExportIDLabel+"="+id,
		"--format", "{{.ID}}",
	).Output()
	if err != nil {
		return err
	}
	cid := strings.TrimSpace(string(out))
	if cid == "" {
		return nil
	}
	if !fullDockerID.MatchString(cid) {
		return errors.New("unexpected export container ID")
	}
	if err := exec.CommandContext(ctx, s.cfg.Docker, "rm", "-f", cid).Run(); err != nil {
		out, queryErr := exec.CommandContext(ctx, s.cfg.Docker, "ps", "-a", "--filter", "id="+cid, "--format", "{{.ID}}").Output()
		if queryErr != nil || len(bytes.TrimSpace(out)) != 0 {
			return err
		}
	}
	return nil
}
