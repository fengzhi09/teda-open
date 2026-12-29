package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"teda/internal/runmodel"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestArtifactsGetUTF8BoundaryChineseEmojiMisalignedAndInvalidViaRPC(t *testing.T) {
	ctx := context.Background()
	// 构造超过 64KiB 的中文+emoji 补丁，使多字节 UTF-8 字符落在 65536 字节分页边界上。
	padLine := "// 中文补丁分页边界核对行🚀🎉0123456789abcdef0123456789abcdef\n"
	bigBody := codingMainFixed + strings.Repeat(padLine, 1300)

	env := newCodingTaskEnv(t, func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
		return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(bigBody), 0o600)
	})
	b := env.start(t, env.rtDir)
	done := runCodingTaskToSucceeded(t, env, b, "产物UTF8分页", "生成含中文与emoji的跨页补丁", "art-utf8")

	patchArt := done.Artifacts[0]
	curRun := done.Runs[0].Run

	// 1. 通过 ui.artifacts.get 逐页读取完整补丁，逐字节还原且无 U+FFFD、摘要精确匹配。
	var reassembled bytes.Buffer
	var offset uint64
	pages := 0
	for {
		page, err := b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
			TaskID:              done.TaskID,
			Ref:                 patchArt.Ref,
			Offset:              offset,
			ExpectedRun:         curRun,
			ExpectedCandidateID: patchArt.CandidateID,
			ExpectedPatchDigest: patchArt.PatchDigest,
		})
		if err != nil {
			t.Fatalf("GetArtifact page=%d offset=%d: %v", pages, offset, err)
		}
		if !utf8.ValidString(page.Data) || strings.Contains(page.Data, "\uFFFD") {
			t.Fatalf("GetArtifact page=%d offset=%d: invalid UTF-8 or U+FFFD", pages, offset)
		}
		if page.NextOffset != offset+uint64(len(page.Data)) {
			t.Fatalf("GetArtifact page=%d: next_offset=%d != offset(%d)+len(%d)", pages, page.NextOffset, offset, len(page.Data))
		}
		if !page.EOF && page.NextOffset <= offset {
			t.Fatalf("GetArtifact page=%d: non-advancing pagination", pages)
		}
		reassembled.WriteString(page.Data)
		pages++
		if page.EOF {
			break
		}
		offset = page.NextOffset
	}
	if pages < 2 {
		t.Fatalf("expected multi-page patch (>64KiB), got %d page(s)", pages)
	}
	if got := sha256HexBytes(reassembled.Bytes()); got != patchArt.PatchDigest {
		t.Fatalf("reassembled patch digest=%s want=%s", got, patchArt.PatchDigest)
	}

	// 2. 半字符偏移（汉字内部与 emoji 内部）必须返回非重试 InvalidArgument。
	patchBytes := reassembled.Bytes()
	zhIdx := bytes.Index(patchBytes, []byte("中"))
	emojiIdx := bytes.Index(patchBytes, []byte("🚀"))
	if zhIdx < 0 || emojiIdx < 0 {
		t.Fatalf("expected Chinese and emoji in reassembled patch")
	}
	for _, badOff := range []uint64{uint64(zhIdx + 1), uint64(emojiIdx + 2)} {
		_, err := b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
			TaskID:              done.TaskID,
			Ref:                 patchArt.Ref,
			Offset:              badOff,
			ExpectedRun:         curRun,
			ExpectedCandidateID: patchArt.CandidateID,
			ExpectedPatchDigest: patchArt.PatchDigest,
		})
		var uerr *uiclient.Error
		if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeInvalidArgument || uerr.Retryable {
			t.Fatalf("mid-rune offset=%d: expected non-retryable InvalidArgument, got %v", badOff, err)
		}
	}

	// 3. 越界偏移（超过 EOF 及 MaxUint64）返回空页与 EOF=true。
	for _, oob := range []uint64{uint64(len(patchBytes)) + 1024, math.MaxUint64} {
		page, err := b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
			TaskID:              done.TaskID,
			Ref:                 patchArt.Ref,
			Offset:              oob,
			ExpectedRun:         curRun,
			ExpectedCandidateID: patchArt.CandidateID,
			ExpectedPatchDigest: patchArt.PatchDigest,
		})
		if err != nil || page.Data != "" || !page.EOF || page.NextOffset != oob {
			t.Fatalf("oob offset=%d: page=%+v err=%v", oob, page, err)
		}
	}

	// 4. fallback ArtifactReader 路径同样按 UTF-8 码点边界分页且拒绝非法 UTF-8。
	fallbackRaw := []byte(strings.Repeat("a", 65535) + "中文🚀结尾\n")
	fallbackBinding := verification.ArtifactBinding{
		TaskID:      done.TaskID,
		Ref:         patchArt.Ref,
		Kind:        "patch",
		CandidateID: runmodel.ArtifactID(patchArt.CandidateID),
		Run:         runmodel.RunID(curRun),
		PatchDigest: sha256HexBytes(fallbackRaw),
		UTF8Text:    true,
	}
	memReader := &memArtifactReader{raw: fallbackRaw}
	vp1, err := readAndVerifyFallbackArtifact(ctx, memReader, fallbackBinding, 0)
	if err != nil || vp1.Page.EOF || len(vp1.Page.Data) != 65535 || vp1.Page.Next != 65535 {
		t.Fatalf("fallback page 0: vp=%+v err=%v", vp1, err)
	}
	vp2, err := readAndVerifyFallbackArtifact(ctx, memReader, fallbackBinding, vp1.Page.Next)
	if err != nil || !vp2.Page.EOF || string(vp2.Page.Data) != "中文🚀结尾\n" {
		t.Fatalf("fallback page 1: vp=%+v err=%v", vp2, err)
	}
	if _, err := readAndVerifyFallbackArtifact(ctx, memReader, fallbackBinding, 65536); !errors.Is(err, verification.ErrUTF8OffsetMisaligned) {
		t.Fatalf("fallback mid-rune offset: want ErrUTF8OffsetMisaligned, got %v", err)
	}
	badRaw := []byte("bad-utf8:\xb0\xa1\x00")
	badBinding := fallbackBinding
	badBinding.PatchDigest = sha256HexBytes(badRaw)
	if _, err := readAndVerifyFallbackArtifact(ctx, &memArtifactReader{raw: badRaw}, badBinding, 0); !errors.Is(err, verification.ErrNonUTF8Content) {
		t.Fatalf("fallback invalid/binary artifact: want ErrNonUTF8Content, got %v", err)
	}

	// 5. 磁盘补丁篡改在半字符偏移请求下仍优先返回 CodeEvidenceUnavailable。
	patchPath := filepath.Join(env.verify.root, "tasks", done.TaskID, "artifacts", "patch-"+patchArt.CandidateID+".txt")
	tampered := append([]byte(nil), patchBytes...)
	tampered[0] ^= 0x01
	if err := os.WriteFile(patchPath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.cli.GetArtifact(ctx, uiprotocol.ArtifactsGetArgs{
		TaskID: done.TaskID,
		Ref:    patchArt.Ref,
		Offset: uint64(zhIdx + 1),
	})
	var uerr *uiclient.Error
	if !errors.As(err, &uerr) || uerr.Code != uiprotocol.CodeEvidenceUnavailable {
		t.Fatalf("tampered patch at mid-rune offset must return EvidenceUnavailable, got %v", err)
	}
}

type memArtifactReader struct {
	raw []byte
}

func (m *memArtifactReader) ReadArtifact(_ context.Context, _, _ string, offset uint64) (verification.ArtifactPage, error) {
	total := uint64(len(m.raw))
	if offset >= total {
		return verification.ArtifactPage{Data: []byte{}, Next: offset, EOF: true}, nil
	}
	end := offset + verification.ArtifactPageSize
	if end > total || end < offset {
		end = total
	}
	out := make([]byte, end-offset)
	copy(out, m.raw[offset:end])
	return verification.ArtifactPage{Data: out, Next: end, EOF: end >= total}, nil
}
