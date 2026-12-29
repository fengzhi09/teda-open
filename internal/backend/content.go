package backend

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"

	"teda/internal/session"
	"teda/internal/uiprotocol"
)

// 只读查看预算与 v0.2 reader 保持一致。
const (
	maxViewBytes = 256 << 10
	maxViewLines = 2000
)

func (s *Service) viewContent(ctx context.Context, in uiprotocol.ContentViewArgs) (uiprotocol.ContentViewOut, *uiprotocol.Problem) {
	if strings.TrimSpace(in.SourceRef) == "" {
		return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeInvalidArgument, "source_ref 必填。", false)
	}
	src, ok := s.lookupSource(in.SourceRef)
	if !ok {
		return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeNotFound, "来源引用在本实例中不存在或已失效。", false)
	}
	if src.resource != uiprotocol.ResourceFile && src.resource != uiprotocol.ResourceSkill {
		return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeInvalidArgument, "该来源不是可查看的文件或技能。", false)
	}

	var reader io.Reader
	var size int64
	switch src.kind {
	case kindAllowFile:
		if src.handle == nil {
			return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeDependencyUnavailable, "该授权文件句柄已释放。", false)
		}
		reader = io.NewSectionReader(src.handle, 0, src.size)
		size = src.size
	case kindRootFile, kindSkill:
		s.mu.Lock()
		scope := s.scopes[src.root]
		s.mu.Unlock()
		if scope == nil {
			return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeDependencyUnavailable, "授权根目录不可用。", true)
		}
		handle, err := scope.Open(src.rel)
		if err != nil {
			return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeAccessDenied, "无法在授权根目录内打开该文件。", false)
		}
		defer handle.Close()
		info, err := handle.Stat()
		if err != nil {
			return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeDependencyUnavailable, "无法读取文件属性。", true)
		}
		if !info.Mode().IsRegular() {
			return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeAccessDenied, "目标不是普通文件。", false)
		}
		reader = handle
		size = info.Size()
	default:
		return uiprotocol.ContentViewOut{}, problem(uiprotocol.CodeInvalidArgument, "该来源不支持查看。", false)
	}

	body, lines, partial, reason, err := boundedRead(ctx, reader)
	if err != nil {
		return uiprotocol.ContentViewOut{}, mapError(ctx, err, "读取文件失败，未提供完整视图。")
	}
	return uiprotocol.ContentViewOut{
		SourceRef:     src.ref,
		Label:         safeText(src.label),
		SizeBytes:     size,
		Lines:         lines,
		Body:          body,
		Partial:       partial,
		PartialReason: reason,
	}, nil
}

// boundedRead 保留 v0.2 的读取语义：最多 2000 行、256KiB，超出即明确标记 partial。
func boundedRead(ctx context.Context, src io.Reader) (string, int, bool, string, error) {
	reader := bufio.NewReaderSize(io.LimitReader(src, maxViewBytes+1), 4096)
	lines := []string{}
	readBytes := 0
	lineTruncated := false
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, false, "", err
		}
		if len(lines) >= maxViewLines {
			lineTruncated = true
			break
		}
		line, err := reader.ReadString('\n')
		readBytes += len(line)
		if readBytes > maxViewBytes {
			line = line[:len(line)-(readBytes-maxViewBytes)]
		}
		if line != "" {
			lines = append(lines, strings.TrimRight(line, "\r\n"))
		}
		if readBytes > maxViewBytes {
			break
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return "", 0, false, "", errors.New("读取中断")
			}
			break
		}
	}
	byteTruncated := readBytes > maxViewBytes
	reason := ""
	switch {
	case byteTruncated:
		reason = "已到达字节上限，内容可能不全"
	case lineTruncated:
		reason = "已到达行数上限，内容可能不全"
	}
	return session.SafeText(session.Redact(strings.Join(lines, "\n"))), len(lines), byteTruncated || lineTruncated, reason, nil
}
