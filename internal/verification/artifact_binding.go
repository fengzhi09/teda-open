package verification

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"teda/internal/runmodel"
)

var sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ArtifactBinding 描述一次冻结产物读取必须满足的可信任务绑定预期。
type ArtifactBinding struct {
	TaskID         string
	Ref            string
	Kind           string // "patch" 或 "report"，为空时由 Ref 推导
	CandidateID    runmodel.ArtifactID
	Run            runmodel.RunID
	Baseline       runmodel.ArtifactID
	BaselineDigest string
	TreeDigest     string
	PatchDigest    string
	VerifierDigest string
	UTF8Text       bool // 可选：为 true 时按 UTF-8 码点边界无损分页并拒绝二进制/非法 UTF-8/半字符偏移/过小窗口
	MaxBytes       int  // 可选：单页字节上限（<=0 或 >ArtifactPageSize 时使用 ArtifactPageSize）
}

// VerifiedArtifactPage 是一页已通过可信绑定与完整实际内容核对的产物内容。
type VerifiedArtifactPage struct {
	Page           ArtifactPage
	Kind           string
	CandidateID    runmodel.ArtifactID
	Run            runmodel.RunID
	Baseline       runmodel.ArtifactID
	BaselineDigest string
	TreeDigest     string
	PatchDigest    string
	VerifierDigest string
	ContentDigest  string
	ReportVerdict  runmodel.Verdict
	TotalBytes     uint64
}

// BoundArtifactReader 是支持按可信任务、运行与摘要绑定核对每页实际内容的产物存储端口。
// *Store 默认实现该接口。
type BoundArtifactReader interface {
	ReadBoundArtifact(ctx context.Context, binding ArtifactBinding, offset uint64) (VerifiedArtifactPage, error)
}

// IsSHA256Hex 报告 s 是否为规范的 64 位小写十六进制 SHA-256 摘要。
func IsSHA256Hex(s string) bool {
	return sha256HexPattern.MatchString(s)
}

// ParseArtifactRef 严格解析产物引用（patch/<cand> 或 report/<cand>）。
func ParseArtifactRef(ref string) (kind string, candID runmodel.ArtifactID, ok bool) {
	m := refPattern.FindStringSubmatch(ref)
	if m == nil {
		return "", "", false
	}
	return m[1], runmodel.ArtifactID(m[2]), true
}

// ExpectedCandidateID 复算 Freeze 派生的规范候选 ID，用以防伪造或跨运行错绑。
func ExpectedCandidateID(task runmodel.TaskID, run runmodel.RunID, baseline runmodel.ArtifactID, treeDigest, patchDigest string) runmodel.ArtifactID {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s", task, run, baseline, treeDigest, patchDigest)
	return runmodel.ArtifactID("cand-" + hex.EncodeToString(h.Sum(nil))[:32])
}

type boundReportHeader struct {
	Candidate      runmodel.ArtifactID `json:"candidate"`
	Run            runmodel.RunID      `json:"run"`
	Baseline       runmodel.ArtifactID `json:"baseline"`
	TreeDigest     string              `json:"tree_digest"`
	PatchDigest    string              `json:"patch_digest"`
	VerifierDigest string              `json:"verifier_digest"`
	Verdict        runmodel.Verdict    `json:"verdict"`
}

func validateArtifactBinding(b ArtifactBinding) (kind string, candID runmodel.ArtifactID, err error) {
	if !taskIDPattern.MatchString(b.TaskID) {
		return "", "", fmt.Errorf("%w: task id %q", ErrInvalid, b.TaskID)
	}
	kind, candID, ok := ParseArtifactRef(b.Ref)
	if !ok {
		return "", "", fmt.Errorf("%w: artifact ref %q", ErrInvalid, b.Ref)
	}
	if b.Kind != "" && b.Kind != kind {
		return "", "", fmt.Errorf("%w: artifact kind %q does not match ref %q", ErrTampered, b.Kind, b.Ref)
	}
	if b.CandidateID != "" && b.CandidateID != candID {
		return "", "", fmt.Errorf("%w: candidate %q does not match ref %q", ErrTampered, b.CandidateID, b.Ref)
	}
	if !runIDPattern.MatchString(string(b.Run)) {
		return "", "", fmt.Errorf("%w: run id %q", ErrInvalid, b.Run)
	}
	if !IsSHA256Hex(b.PatchDigest) {
		return "", "", fmt.Errorf("%w: invalid patch digest %q", ErrTampered, b.PatchDigest)
	}
	if b.Baseline != "" && b.TreeDigest != "" {
		wantID := ExpectedCandidateID(runmodel.TaskID(b.TaskID), b.Run, b.Baseline, b.TreeDigest, b.PatchDigest)
		if wantID != candID {
			return "", "", fmt.Errorf("%w: candidate id %s does not match task/run/baseline/tree/patch binding", ErrTampered, candID)
		}
	}
	return kind, candID, nil
}

// VerifyPatchContent 核对完整补丁字节的实际 SHA-256 与可信绑定中的 PatchDigest 一致。
func VerifyPatchContent(raw []byte, binding ArtifactBinding) (string, error) {
	kind, _, err := validateArtifactBinding(binding)
	if err != nil {
		return "", err
	}
	if kind != "patch" {
		return "", fmt.Errorf("%w: expected patch ref, got %q", ErrInvalid, binding.Ref)
	}
	actual := hex.EncodeToString(sha256Sum(raw))
	if actual != binding.PatchDigest {
		return "", fmt.Errorf("%w: patch content digest %s does not match expected %s", ErrTampered, actual, binding.PatchDigest)
	}
	return actual, nil
}

// VerifyReportContent 严格解析并核对独立验收报告 JSON 中的候选、运行、补丁摘要、基线、树摘要、验收器摘要与结论。
func VerifyReportContent(raw []byte, binding ArtifactBinding) (runmodel.Verdict, string, error) {
	kind, candID, err := validateArtifactBinding(binding)
	if err != nil {
		return "", "", err
	}
	if kind != "report" {
		return "", "", fmt.Errorf("%w: expected report ref, got %q", ErrInvalid, binding.Ref)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", fmt.Errorf("%w: report content is not a JSON object", ErrTampered)
	}
	var hdr boundReportHeader
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&hdr); err != nil {
		return "", "", fmt.Errorf("%w: invalid report JSON: %v", ErrTampered, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return "", "", fmt.Errorf("%w: trailing data in report JSON", ErrTampered)
	}
	if hdr.Candidate != candID {
		return "", "", fmt.Errorf("%w: report candidate %q does not match %q", ErrTampered, hdr.Candidate, candID)
	}
	if hdr.Run != binding.Run {
		return "", "", fmt.Errorf("%w: report run %q does not match %q", ErrTampered, hdr.Run, binding.Run)
	}
	if hdr.PatchDigest == "" || hdr.PatchDigest != binding.PatchDigest {
		return "", "", fmt.Errorf("%w: report patch_digest %q does not match %q", ErrTampered, hdr.PatchDigest, binding.PatchDigest)
	}
	if binding.VerifierDigest != "" && hdr.VerifierDigest != binding.VerifierDigest {
		return "", "", fmt.Errorf("%w: report verifier_digest %q does not match %q", ErrTampered, hdr.VerifierDigest, binding.VerifierDigest)
	}
	if hdr.Baseline != "" && binding.Baseline != "" && hdr.Baseline != binding.Baseline {
		return "", "", fmt.Errorf("%w: report baseline %q does not match %q", ErrTampered, hdr.Baseline, binding.Baseline)
	}
	if hdr.TreeDigest != "" && binding.TreeDigest != "" && hdr.TreeDigest != binding.TreeDigest {
		return "", "", fmt.Errorf("%w: report tree_digest %q does not match %q", ErrTampered, hdr.TreeDigest, binding.TreeDigest)
	}
	switch hdr.Verdict {
	case runmodel.VerdictVerified, runmodel.VerdictRejected, runmodel.VerdictInconclusive:
	default:
		return "", "", fmt.Errorf("%w: report verdict %q is invalid", ErrTampered, hdr.Verdict)
	}
	return hdr.Verdict, hex.EncodeToString(sha256Sum(raw)), nil
}

func openVerifiedRegularFile(dir, name string) (*os.File, os.FileInfo, error) {
	if fi, err := os.Lstat(dir); err != nil {
		return nil, nil, err
	} else if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%w: artifact directory is not a real directory", ErrTampered)
	}
	p := filepath.Join(dir, name)
	if !within(dir, p) {
		return nil, nil, fmt.Errorf("%w: artifact path escape", ErrInvalid)
	}
	lfi, err := os.Lstat(p)
	if err != nil {
		return nil, nil, err
	}
	if !lfi.Mode().IsRegular() || lfi.Mode()&fs.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%w: artifact is not a regular file", ErrTampered)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
	ffi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: artifact file changed during open", ErrTampered)
	}
	return f, ffi, nil
}

func (s *Store) verifyCandidateManifestFile(artDir string, candID runmodel.ArtifactID, expectedTreeDigest string) error {
	if strings.TrimSpace(expectedTreeDigest) == "" {
		return nil
	}
	f, fi, err := openVerifiedRegularFile(artDir, "candidate-"+string(candID)+".manifest.json")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: candidate manifest missing for %s", ErrTampered, candID)
		}
		return err
	}
	defer f.Close()
	maxManifest := s.cfg.MaxFileBytes
	if maxManifest < 8<<20 {
		maxManifest = 8 << 20
	}
	if fi.Size() > maxManifest {
		return fmt.Errorf("%w: candidate manifest exceeds size limit", ErrTampered)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxManifest+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxManifest {
		return fmt.Errorf("%w: candidate manifest grew past size limit", ErrTampered)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("%w: invalid candidate manifest: %v", ErrTampered, err)
	}
	if m.Digest() != expectedTreeDigest {
		return fmt.Errorf("%w: candidate manifest digest mismatch", ErrTampered)
	}
	return nil
}

// ReadBoundArtifact 在单次打开的文件句柄上核对完整产物内容与可信任务/运行/摘要绑定，
// 仅在全部核对通过后返回请求偏移量处的一页（最多 64KiB）。每页均重算核对，防跨页替换或伪造。
func (s *Store) ReadBoundArtifact(ctx context.Context, binding ArtifactBinding, offset uint64) (VerifiedArtifactPage, error) {
	if err := ctx.Err(); err != nil {
		return VerifiedArtifactPage{}, err
	}
	kind, candID, err := validateArtifactBinding(binding)
	if err != nil {
		return VerifiedArtifactPage{}, err
	}
	td, err := s.taskDir(binding.TaskID)
	if err != nil {
		return VerifiedArtifactPage{}, err
	}
	if fi, err := os.Lstat(td); err != nil {
		return VerifiedArtifactPage{}, err
	} else if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return VerifiedArtifactPage{}, fmt.Errorf("%w: task dir is not a real directory", ErrTampered)
	}
	artDir := filepath.Join(td, "artifacts")
	ext := "txt"
	if kind == "report" {
		ext = "json"
	}
	fileName := kind + "-" + string(candID) + "." + ext

	// 核对 Freeze 同步落盘的候选清单，防止绕过冻结流程向 artifacts 目录投递伪造文件。
	if err := s.verifyCandidateManifestFile(artDir, candID, binding.TreeDigest); err != nil {
		return VerifiedArtifactPage{}, err
	}

	f, fi, err := openVerifiedRegularFile(artDir, fileName)
	if err != nil {
		return VerifiedArtifactPage{}, err
	}
	defer f.Close()

	if binding.UTF8Text && binding.MaxBytes < 0 {
		return VerifiedArtifactPage{}, fmt.Errorf("%w: max_bytes cannot be negative", ErrInvalid)
	}
	pageSize := ArtifactPageSize
	if binding.MaxBytes > 0 && binding.MaxBytes < ArtifactPageSize {
		pageSize = binding.MaxBytes
	}

	if kind == "report" {
		maxReport := s.cfg.MaxFileBytes
		if maxReport < 8<<20 {
			maxReport = 8 << 20
		}
		if fi.Size() > maxReport {
			return VerifiedArtifactPage{}, fmt.Errorf("%w: report artifact exceeds size limit", ErrTampered)
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxReport+1))
		if err != nil {
			return VerifiedArtifactPage{}, err
		}
		if int64(len(raw)) > maxReport {
			return VerifiedArtifactPage{}, fmt.Errorf("%w: report artifact grew past size limit", ErrTampered)
		}
		verdict, contentDigest, err := VerifyReportContent(raw, binding)
		if err != nil {
			return VerifiedArtifactPage{}, err
		}
		total := uint64(len(raw))
		var page ArtifactPage
		if binding.UTF8Text {
			data, next, eof, err := SliceUTF8Page(raw, offset, pageSize)
			if err != nil {
				return VerifiedArtifactPage{}, err
			}
			page = ArtifactPage{Data: data, Next: next, EOF: eof}
		} else {
			page = sliceArtifactPageWithLimit(raw, offset, pageSize)
		}
		return VerifiedArtifactPage{
			Page:           page,
			Kind:           kind,
			CandidateID:    candID,
			Run:            binding.Run,
			Baseline:       binding.Baseline,
			BaselineDigest: binding.BaselineDigest,
			TreeDigest:     binding.TreeDigest,
			PatchDigest:    binding.PatchDigest,
			VerifierDigest: binding.VerifierDigest,
			ContentDigest:  contentDigest,
			ReportVerdict:  verdict,
			TotalBytes:     total,
		}, nil
	}

	// kind == "patch": 单句柄流式计算全文件 SHA-256，同时截取 [offset, offset+pageSize) 窗口，消除 TOCTOU。
	maxPatch := s.cfg.MaxTotalBytes
	if maxPatch < 64<<20 {
		maxPatch = 64 << 20
	}
	if fi.Size() > maxPatch {
		return VerifiedArtifactPage{}, fmt.Errorf("%w: patch artifact exceeds size limit", ErrTampered)
	}
	h := sha256.New()
	buf := make([]byte, 32<<10)
	var (
		pos                uint64
		pageBuf            []byte
		utf8Val            utf8StreamValidator
		byteAfterWindow    byte
		hasByteAfterWindow bool
	)
	pageEnd := offset + uint64(pageSize)
	if pageEnd < offset {
		pageEnd = ^uint64(0)
	}
	for {
		if err := ctx.Err(); err != nil {
			return VerifiedArtifactPage{}, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			nextPos := pos + uint64(n)
			if nextPos > uint64(maxPatch) {
				return VerifiedArtifactPage{}, fmt.Errorf("%w: patch artifact grew past size limit", ErrTampered)
			}
			_, _ = h.Write(chunk)
			if binding.UTF8Text {
				utf8Val.Write(chunk)
			}
			if nextPos > offset && pos < pageEnd {
				lo := uint64(0)
				if offset > pos {
					lo = offset - pos
				}
				hi := uint64(n)
				if nextPos > pageEnd {
					hi = pageEnd - pos
				}
				if hi > lo {
					pageBuf = append(pageBuf, chunk[lo:hi]...)
				}
			}
			if binding.UTF8Text && !hasByteAfterWindow && pageEnd < ^uint64(0) && pos <= pageEnd && pageEnd < nextPos {
				byteAfterWindow = chunk[pageEnd-pos]
				hasByteAfterWindow = true
			}
			pos = nextPos
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return VerifiedArtifactPage{}, rerr
		}
	}
	actualDigest := hex.EncodeToString(h.Sum(nil))
	if actualDigest != binding.PatchDigest {
		return VerifiedArtifactPage{}, fmt.Errorf("%w: patch content digest %s does not match expected %s", ErrTampered, actualDigest, binding.PatchDigest)
	}
	if pageBuf == nil {
		pageBuf = []byte{}
	}
	var page ArtifactPage
	if binding.UTF8Text {
		if !utf8Val.Valid() {
			return VerifiedArtifactPage{}, ErrNonUTF8Content
		}
		if offset >= pos {
			page = ArtifactPage{Data: []byte{}, Next: offset, EOF: true}
		} else {
			if len(pageBuf) == 0 || !utf8.RuneStart(pageBuf[0]) {
				return VerifiedArtifactPage{}, fmt.Errorf("%w: byte offset %d is inside a multi-byte UTF-8 rune", ErrUTF8OffsetMisaligned, offset)
			}
			end := len(pageBuf)
			if hasByteAfterWindow && !utf8.RuneStart(byteAfterWindow) {
				end = len(pageBuf) - 1
				for end > 0 && !utf8.RuneStart(pageBuf[end]) {
					end--
				}
				if end == 0 {
					return VerifiedArtifactPage{}, fmt.Errorf("%w: rune at byte offset %d exceeds page window %d", ErrUTF8WindowTooSmall, offset, pageSize)
				}
			}
			next := offset + uint64(end)
			page = ArtifactPage{Data: pageBuf[:end], Next: next, EOF: next >= pos}
		}
	} else if offset >= pos {
		page = ArtifactPage{Data: []byte{}, Next: offset, EOF: true}
	} else {
		next := offset + uint64(len(pageBuf))
		page = ArtifactPage{Data: pageBuf, Next: next, EOF: next >= pos}
	}
	return VerifiedArtifactPage{
		Page:           page,
		Kind:           kind,
		CandidateID:    candID,
		Run:            binding.Run,
		Baseline:       binding.Baseline,
		BaselineDigest: binding.BaselineDigest,
		TreeDigest:     binding.TreeDigest,
		PatchDigest:    binding.PatchDigest,
		VerifierDigest: binding.VerifierDigest,
		ContentDigest:  actualDigest,
		TotalBytes:     pos,
	}, nil
}

func sliceArtifactPage(raw []byte, offset uint64) ArtifactPage {
	return sliceArtifactPageWithLimit(raw, offset, ArtifactPageSize)
}

func sliceArtifactPageWithLimit(raw []byte, offset uint64, limit int) ArtifactPage {
	if limit <= 0 || limit > ArtifactPageSize {
		limit = ArtifactPageSize
	}
	total := uint64(len(raw))
	if offset >= total {
		return ArtifactPage{Data: []byte{}, Next: offset, EOF: true}
	}
	end := offset + uint64(limit)
	if end > total || end < offset {
		end = total
	}
	out := make([]byte, end-offset)
	copy(out, raw[offset:end])
	return ArtifactPage{Data: out, Next: end, EOF: end >= total}
}

type utf8StreamValidator struct {
	invalid bool
	tail    [utf8.UTFMax]byte
	tailLen int
}

func (v *utf8StreamValidator) Write(chunk []byte) {
	if v.invalid || len(chunk) == 0 {
		return
	}
	if bytes.IndexByte(chunk, 0) >= 0 {
		v.invalid = true
		return
	}
	rest := chunk
	if v.tailLen > 0 {
		var bridge [utf8.UTFMax * 2]byte
		n := copy(bridge[:], v.tail[:v.tailLen])
		take := utf8.UTFMax
		if take > len(rest) {
			take = len(rest)
		}
		n += copy(bridge[n:], rest[:take])
		consumed := 0
		for consumed < v.tailLen {
			if !utf8.FullRune(bridge[consumed:n]) {
				v.tailLen = copy(v.tail[:], bridge[consumed:n])
				return
			}
			r, size := utf8.DecodeRune(bridge[consumed:n])
			if r == utf8.RuneError && size == 1 {
				v.invalid = true
				return
			}
			consumed += size
		}
		rest = rest[consumed-v.tailLen:]
		v.tailLen = 0
		if len(rest) == 0 {
			return
		}
	}

	cut := len(rest)
	maxLookback := utf8.UTFMax - 1
	if maxLookback > len(rest) {
		maxLookback = len(rest)
	}
	for back := 1; back <= maxLookback; back++ {
		idx := len(rest) - back
		if utf8.RuneStart(rest[idx]) {
			if !utf8.FullRune(rest[idx:]) {
				cut = idx
			}
			break
		}
	}
	if !utf8.Valid(rest[:cut]) {
		v.invalid = true
		return
	}
	if cut < len(rest) {
		v.tailLen = copy(v.tail[:], rest[cut:])
	}
}

func (v *utf8StreamValidator) Valid() bool {
	return !v.invalid && v.tailLen == 0
}
