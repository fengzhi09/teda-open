package backend

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"teda/internal/filelock"
	"teda/internal/privatepath"
	"teda/internal/uiprotocol"
)

// Keep individual receipts private. Limit only the web projection, not the
// durable evidence or the command deduplication window.
const professionEvaluationBytes = 512 << 10

type evaluationRecord struct {
	Report uiprotocol.ProfessionEvaluation `json:"report"`
	Digest string                          `json:"digest"`
}

func evaluationDigest(dir string, r uiprotocol.ProfessionEvaluation) string {
	raw, _ := json.Marshal(r)
	return professionSHA(dir + "\x00" + string(raw))
}

func writeProfessionEvaluation(dir string, r uiprotocol.ProfessionEvaluation) error {
	raw, err := json.Marshal(evaluationRecord{Report: r, Digest: evaluationDigest(dir, r)})
	if err != nil || len(raw) > professionEvaluationBytes {
		return os.ErrInvalid
	}
	return writeChatHistoryAtomic(dir, r.RunID+".json", raw)
}

func readProfessionEvaluation(dir, id string) (uiprotocol.ProfessionEvaluation, int, error) {
	var e evaluationRecord
	raw, err := readProfessionFile(filepath.Join(dir, id+".json"), professionEvaluationBytes)
	if err != nil {
		return e.Report, 0, err
	}
	if json.Unmarshal(raw, &e) != nil || e.Report.RunID != id || e.Digest != evaluationDigest(dir, e.Report) {
		return uiprotocol.ProfessionEvaluation{}, 0, os.ErrInvalid
	}
	return e.Report, len(raw), nil
}

func openEvaluationLease(dir string, flags int) (*os.File, error) {
	path := filepath.Join(dir, "evaluation.lock")
	st, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && (!st.Mode().IsRegular() || !privatepath.Owned(path, st)) {
		return nil, os.ErrPermission
	}
	return os.OpenFile(path, flags, 0600)
}

// 另一后台可能持有同一目标的评测租约。只认与该租约绑定的实际运行号。
func (j *professionJobs) live(dir, id string) bool {
	if j.dir == dir {
		return j.runID == id
	}
	lease, err := openEvaluationLease(dir, os.O_RDWR)
	if err != nil {
		return false
	}
	defer lease.Close()
	if !errors.Is(filelock.TryLockExclusive(lease), filelock.ErrWouldBlock) {
		return false
	}
	owner, err := readProfessionFile(filepath.Join(dir, "evaluation.owner"), 64)
	return err == nil && string(owner) == id
}

func (j *professionJobs) history(dir string) ([]uiprotocol.ProfessionEvaluation, *uiprotocol.Problem) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, professionStoreProblem()
	}
	var files []os.FileInfo
	for _, f := range entries {
		if strings.HasPrefix(f.Name(), "eval-") && strings.HasSuffix(f.Name(), ".json") {
			info, err := f.Info()
			if err != nil {
				return nil, professionStoreProblem()
			}
			files = append(files, info)
		}
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int { return b.ModTime().Compare(a.ModTime()) })
	var out []uiprotocol.ProfessionEvaluation
	size := 0
	for _, f := range files {
		if f.Size() > professionEvaluationBytes || !f.Mode().IsRegular() {
			return nil, professionStoreProblem()
		}
		if len(out) >= 12 || int64(size)+f.Size() > professionEvaluationBytes {
			break
		}
		id := strings.TrimSuffix(f.Name(), ".json")
		r, n, err := readProfessionEvaluation(dir, id)
		if err != nil {
			return nil, professionStoreProblem()
		}
		if r.Status == "running" && !j.live(dir, id) {
			r.Status, r.Reason = "interrupted", "原进程已停止，保留已收到的答卷。"
			for i := range r.Cases {
				if r.Cases[i].Change == "pending" {
					r.Cases[i].Change = "inconclusive"
				}
			}
		}
		out = append(out, r)
		size += n
	}
	return out, nil
}
