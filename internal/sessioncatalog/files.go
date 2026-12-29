package sessioncatalog

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 文件发现的预算上限。结果预算与扫描工作预算分开：前者限制返回条数，后者限制实际工作量。
const (
	// MaxFileEntries 是一次搜索最多返回的文件条数（结果预算）。
	MaxFileEntries = 200
	// MaxFileDepth 是从根目录起算的最大目录层数。
	MaxFileDepth = 6
	// MaxFileBytes 是本次搜索累计计入的文件字节预算。
	MaxFileBytes int64 = 32 << 20
	// MaxFileScanned 是一次搜索最多检查的普通文件数（扫描工作预算）。
	MaxFileScanned = 2000
	// dirBatchSize 是每次目录读取的批次上限，避免一次性读入超大目录。
	dirBatchSize = 128
	// DefaultSearchTimeout 是调用方未给截止时间时使用的默认截止时间。
	DefaultSearchTimeout = 5 * time.Second
)

// skippedDirs 是不进入的大目录，避免扫家目录规模的依赖树。
// 这些是主动的已知排除，不算结果缺口。
var skippedDirs = map[string]bool{
	".git": true, ".teda": true, "node_modules": true, "vendor": true,
	".venv": true, "venv": true, "dist": true, "build": true, "target": true,
	".idea": true, ".cache": true, "__pycache__": true,
}

// errNoRoot 表示文件发现的根目录缺失或不是绝对目录。
var errNoRoot = errors.New("文件发现需要绝对的根目录")

// FileEntry 是一个发现到的普通文件。Path 是绝对路径，Rel 是相对根目录的路径。
type FileEntry struct {
	Path string
	Rel  string
	Size int64
}

// FileResult 是一次有界文件发现的结果。
// Truncated 表示结果可能不全；Partial 给出可解释的缺口原因，空串表示未触及任何预算。
type FileResult struct {
	Entries   []FileEntry
	Truncated bool
	Partial   string
	Scanned   int
}

// SearchFiles 在 root 下做有界只读发现：只进入 root 及其子目录，不跟随目录符号链接，
// 跳过依赖与缓存目录，并在结果预算（条数、字节）、扫描工作预算、深度、默认截止时间和
// ctx 取消上真正停止扫描。任何工作预算耗尽都会返回带 Partial 原因的不完整结果。
// query 为空时返回全部命中的文件；非空时按相对路径做不区分大小写的子串匹配。
func SearchFiles(ctx context.Context, root, query string) (FileResult, error) {
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return FileResult{}, errNoRoot
	}
	info, err := os.Lstat(root)
	if err != nil {
		return FileResult{}, err
	}
	if !info.IsDir() {
		return FileResult{}, errNoRoot
	}
	parent := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultSearchTimeout)
		defer cancel()
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	result := FileResult{}
	var bytes int64
	halted := false
	mark := func(reason string) {
		result.Truncated = true
		if result.Partial == "" {
			result.Partial = reason
		}
	}
	// ctxErr 区分调用方取消（报错）与本函数默认截止时间（按不完整结果返回）。
	ctxErr := func() error {
		if err := ctx.Err(); err == nil {
			return nil
		} else if parent.Err() != nil {
			return parent.Err()
		} else {
			mark("达到默认截止时间，结果可能不全")
			return nil
		}
	}

	stack := []string{root}
	for len(stack) > 0 && !halted {
		if err := ctxErr(); err != nil {
			return result, err
		}
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		depth := depthOf(root, dir)
		handle, openErr := os.Open(dir)
		if openErr != nil {
			if dir == root {
				return FileResult{}, openErr
			}
			mark("目录 " + dir + " 无法读取，结果可能不全")
			continue
		}
		for !halted {
			if err := ctxErr(); err != nil {
				handle.Close()
				return result, err
			}
			items, readErr := handle.ReadDir(dirBatchSize)
			for _, item := range items {
				name := item.Name()
				full := filepath.Join(dir, name)
				if item.IsDir() {
					if skippedDirs[name] {
						continue
					}
					// 不跟随符号链接目录，避免逃出 root。
					if item.Type()&fs.ModeSymlink != 0 {
						continue
					}
					if depth+1 > MaxFileDepth {
						mark("超过深度预算 " + strconv.Itoa(MaxFileDepth) + " 层的目录未进入，结果可能不全")
						continue
					}
					stack = append(stack, full)
					continue
				}
				if item.Type()&fs.ModeSymlink != 0 || !item.Type().IsRegular() {
					continue
				}
				rel, relErr := filepath.Rel(root, full)
				if relErr != nil {
					mark("路径 " + full + " 无法换算为相对路径，结果可能不全")
					continue
				}
				result.Scanned++
				if result.Scanned > MaxFileScanned {
					mark("达到扫描工作预算 " + strconv.Itoa(MaxFileScanned) + " 项，结果可能不全")
					halted = true
					break
				}
				if needle != "" && !strings.Contains(strings.ToLower(rel), needle) {
					continue
				}
				size := int64(0)
				if fi, statErr := item.Info(); statErr == nil {
					size = fi.Size()
				}
				if bytes+size > MaxFileBytes {
					mark("达到字节预算，结果可能不全")
					halted = true
					break
				}
				bytes += size
				result.Entries = append(result.Entries, FileEntry{Path: full, Rel: rel, Size: size})
				if len(result.Entries) >= MaxFileEntries {
					mark("达到结果条数预算 " + strconv.Itoa(MaxFileEntries) + " 条，结果可能不全")
					halted = true
					break
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					mark("目录 " + dir + " 读取中断，结果可能不全")
				}
				break
			}
			if len(items) == 0 {
				break
			}
		}
		handle.Close()
	}
	sort.Slice(result.Entries, func(i, j int) bool { return result.Entries[i].Rel < result.Entries[j].Rel })
	return result, nil
}

func depthOf(root, dir string) int {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}
