package taskruntime

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"teda/internal/filelock"
	"teda/internal/runmodel"
)

const (
	eventsDirName           = "events"
	eventProbeName          = ".write-probe"
	minSegmentBytes         = 4 << 10
	maxSyncBatchBytes       = 64 << 10
	segmentIndexStrideBytes = 4 << 10 // 稀疏偏移索引步长（按页粒度），仅优化定位 I/O，不构成业务限制
	segmentReadBufBytes     = 4 << 10 // 分页读缓冲大小，避免小页读取过度预读
)

var (
	eventSegmentPattern    = regexp.MustCompile(`^seg-([0-9]{20})\.ndjson$`)
	eventSegmentTmpPattern = regexp.MustCompile(`^seg-([0-9]{20})\.ndjson\.tmp$`)
)

type eventArchiveSummary struct {
	PrunedEvents    uint64 `json:"pruned_events,omitempty"`
	PrunedBytes     int64  `json:"pruned_bytes,omitempty"`
	PrunedBeforeSeq uint64 `json:"pruned_before_seq,omitempty"`
}

type eventOffsetEntry struct {
	seq    uint64
	offset int64
}

type eventSegmentMeta struct {
	taskID         string
	name           string
	path           string
	startSeq       uint64
	maxSeq         uint64
	count          uint64
	size           int64
	unsyncedBytes  int64
	dirty          bool
	duplicateCount uint64             // 与 t.Events 中已存在记录完全等价的幂等副本条数，不重复计入总数
	index          []eventOffsetEntry // 段内稀疏字节偏移索引，只在 Runtime.mu 内读写
}

func (s *eventSegmentMeta) recordIndex(seq uint64, offset int64) {
	if len(s.index) == 0 || offset-s.index[len(s.index)-1].offset >= segmentIndexStrideBytes {
		s.index = append(s.index, eventOffsetEntry{seq: seq, offset: offset})
	}
}

// locateOffset 返回保证不晚于首条 seq > afterSeq 记录的最大稀疏索引偏移及其对应记录序号。
func (s *eventSegmentMeta) locateOffset(afterSeq uint64) (int64, uint64) {
	if afterSeq < s.startSeq || len(s.index) == 0 {
		return 0, s.startSeq
	}
	i := sort.Search(len(s.index), func(i int) bool { return s.index[i].seq > afterSeq })
	if i == 0 {
		return 0, s.index[0].seq
	}
	entry := s.index[i-1]
	return entry.offset, entry.seq
}

type eventSegmentSnap struct {
	path           string
	startSeq       uint64
	maxSeq         uint64
	size           int64
	startOffset    int64
	startOffsetSeq uint64
}

type eventPruneVictim struct {
	taskID string
	path   string
	dir    string
	count  uint64
	size   int64
	maxSeq uint64
}

// eventLog 管理任务高频执行器事件的紧凑增量分段持久化与基于 MaxStateBytes 的容量归档保护。
// 所有元数据变更都在 Runtime.mu 内完成；删除已封存旧段前先通过 state.json 提交归档摘要并
// 释放 Runtime.mu，再持 pruneMu 写锁物理删文件，与并发分页读取（pruneMu 读锁 -> Runtime.mu 快照）
// 构成无环锁序，避免死锁与读到半行/已删文件。
type eventLog struct {
	root            string
	maxBytes        int64
	segTargetBytes  int64
	maxLineBytes    int64
	syncBatchBytes  int64
	pruneMu         sync.RWMutex
	tasks           map[string][]*eventSegmentMeta
	totalBytes      int64
	pendingDirSyncs map[string]bool
	// readBytes 累计分页读取从分段文件实际读入的字节数，用于观测与读放大回归验证。
	readBytes atomic.Int64
}

func isExecutorStreamEvent(kind string) bool {
	switch kind {
	case string(runmodel.EventAssistantText),
		string(runmodel.EventCommandStarted),
		string(runmodel.EventCommandFinished),
		string(runmodel.EventNativeSubagent):
		return true
	default:
		return false
	}
}

func newEventLog(stateDir string, maxBytes int64, maxEventText int) *eventLog {
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	if maxEventText <= 0 {
		maxEventText = 2048
	}
	// 单条记录 JSON 编码上界（考虑 JSON 转义与元数据字段）。
	maxLine := int64(maxEventText)*6 + 1024
	if maxLine < 8<<10 {
		maxLine = 8 << 10
	}
	// 段切分目标完全由既有状态容量上限 MaxStateBytes 派生，不引入独立事件条数常量。
	segTarget := maxBytes / 8
	minSeg := int64(maxEventText) + 512
	if minSeg < minSegmentBytes {
		minSeg = minSegmentBytes
	}
	if segTarget < minSeg {
		segTarget = maxBytes / 2
	}
	if segTarget < minSeg {
		segTarget = minSeg
	}
	syncBatch := segTarget / 4
	if syncBatch > maxSyncBatchBytes {
		syncBatch = maxSyncBatchBytes
	}
	if syncBatch < 4<<10 {
		syncBatch = 4 << 10
	}
	return &eventLog{
		root:            filepath.Join(stateDir, eventsDirName),
		maxBytes:        maxBytes,
		segTargetBytes:  segTarget,
		maxLineBytes:    maxLine,
		syncBatchBytes:  syncBatch,
		tasks:           map[string][]*eventSegmentMeta{},
		pendingDirSyncs: map[string]bool{},
	}
}

func wrapStorageErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrCorrupt) || errors.Is(err, ErrStorage) || errors.Is(err, ErrLimit) {
		return err
	}
	return fmt.Errorf("%w: %s: %v", ErrStorage, op, err)
}

func checkPrivateDir(path string, mustExist bool) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if mustExist {
			return false, wrapStorageErr("stat dir", err)
		}
		return false, nil
	}
	if err != nil {
		return false, wrapStorageErr("stat dir", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return false, fmt.Errorf("%w: %s is not a real directory", ErrCorrupt, filepath.Base(path))
	}
	if !dirPermPrivate(fi) {
		return false, fmt.Errorf("%w: %s must be 0700", ErrCorrupt, filepath.Base(path))
	}
	return true, nil
}

func ensurePrivateDir(path string) (bool, error) {
	exists, err := checkPrivateDir(path, false)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		return false, wrapStorageErr("create dir", err)
	}
	exists, err = checkPrivateDir(path, true)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, fmt.Errorf("%w: dir disappeared after create", ErrStorage)
	}
	return true, nil
}

func probeDirWritable(dir string) error {
	probe := filepath.Join(dir, eventProbeName)
	if fi, err := os.Lstat(probe); err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("%w: event write probe is not a regular file", ErrCorrupt)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return wrapStorageErr("stat event write probe", err)
	}
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return wrapStorageErr("open event write probe", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(probe)
		return wrapStorageErr("close event write probe", err)
	}
	if err := os.Remove(probe); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return wrapStorageErr("remove event write probe", err)
	}
	return nil
}

// checkWritable 在派发新运行前校验事件存储目录可用且可写，阻断存储不可用时的无效启动与重派。
func (el *eventLog) checkWritable(taskID string) error {
	exists, err := checkPrivateDir(el.root, false)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := probeDirWritable(el.root); err != nil {
		return err
	}
	if taskID == "" {
		return nil
	}
	tdir := filepath.Join(el.root, taskID)
	tExists, err := checkPrivateDir(tdir, false)
	if err != nil {
		return err
	}
	if tExists {
		return probeDirWritable(tdir)
	}
	return nil
}

type eventRepairKind int

const (
	repairRemoveFile eventRepairKind = iota + 1
	repairTruncateFile
)

type eventRepair struct {
	kind eventRepairKind
	path string
	size int64
}

// segmentScan 记录单段扫描结果。validEnd 是最后一条完整换行终止有效记录之后的偏移；
// torn 表示该偏移之后存在未提交的尾部撕裂残片。
type segmentScan struct {
	meta     *eventSegmentMeta
	lastAct  *ActivityView
	validEnd int64
	torn     bool
	empty    bool
}

func truncateSegmentFile(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return wrapStorageErr("open torn event segment for truncate", err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return wrapStorageErr("truncate torn event segment", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return wrapStorageErr("sync truncated event segment", err)
	}
	if err := f.Close(); err != nil {
		return wrapStorageErr("close truncated event segment", err)
	}
	return nil
}

func applyEventRepairs(repairs []eventRepair) error {
	if len(repairs) == 0 {
		return nil
	}
	dirs := map[string]bool{}
	for _, r := range repairs {
		switch r.kind {
		case repairTruncateFile:
			if err := truncateSegmentFile(r.path, r.size); err != nil {
				return err
			}
		case repairRemoveFile:
			if err := os.Remove(r.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return wrapStorageErr("remove recovered event file", err)
			}
			dirs[filepath.Dir(r.path)] = true
		}
	}
	for dir := range dirs {
		if err := filelock.SyncDir(dir); err != nil {
			return wrapStorageErr("sync event dir after recovery", err)
		}
	}
	return nil
}

// loadEventLog 启动时校验既有分段事件日志、清理崩溃前已完成元数据提交的孤儿旧段，
// 对最后一段仅含未提交尾部撕裂或未完成末尾空段做安全恢复，并从已落盘事件同步恢复
// st.NextSeq 与任务最近活动，不将全量流式事件常驻内存。
// 所有落盘修复动作均延迟到全目录一致性校验通过后再执行，确保遇到全局/中间损坏时不破坏原始文件。
func loadEventLog(stateDir string, st *persisted, maxBytes int64, maxEventText int) (*eventLog, error) {
	el := newEventLog(stateDir, maxBytes, maxEventText)
	exists, err := checkPrivateDir(el.root, false)
	if err != nil {
		return nil, err
	}
	if !exists {
		return el, nil
	}
	entries, err := os.ReadDir(el.root)
	if err != nil {
		return nil, wrapStorageErr("read events dir", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var (
		maxObservedSeq    uint64
		nonDuplicateBytes int64
		repairs           []eventRepair
		activities        = map[string]*ActivityView{}
	)
	for _, ent := range entries {
		name := ent.Name()
		if name == eventProbeName {
			p := filepath.Join(el.root, name)
			if fi, serr := os.Lstat(p); serr == nil && fi.Mode().IsRegular() && fi.Mode()&fs.ModeSymlink == 0 && fi.Size() == 0 {
				repairs = append(repairs, eventRepair{kind: repairRemoveFile, path: p})
				continue
			}
			return nil, fmt.Errorf("%w: unexpected probe file in events dir", ErrCorrupt)
		}
		if !idPattern.MatchString(name) {
			return nil, fmt.Errorf("%w: unexpected entry %q in events dir", ErrCorrupt, name)
		}
		t := st.Tasks[name]
		if t == nil {
			return nil, fmt.Errorf("%w: orphan event dir for unknown task %q", ErrCorrupt, name)
		}
		tdir := filepath.Join(el.root, name)
		if _, err := checkPrivateDir(tdir, true); err != nil {
			return nil, err
		}
		segs, taskMaxSeq, lastAct, taskRepairs, err := el.loadTaskSegments(tdir, t, st.NextSeq)
		if err != nil {
			return nil, err
		}
		repairs = append(repairs, taskRepairs...)
		if len(segs) > 0 {
			el.tasks[name] = segs
			for _, s := range segs {
				el.totalBytes += s.size
				if s.duplicateCount < s.count {
					nonDuplicateBytes += s.size
				}
			}
		}
		if taskMaxSeq > maxObservedSeq {
			maxObservedSeq = taskMaxSeq
		}
		if lastAct != nil {
			activities[name] = lastAct
		}
	}
	// 容忍崩溃前尚未完成最后一次淘汰的单段边界余量；同时对尚未提交 state.json 的旧记录迁移副本段
	// （duplicateCount == count）放行至启动迁移+归档流程收敛，但拒绝非迁移场景的明显异常超大残留目录。
	hardLimit := el.maxBytes + el.segTargetBytes + el.maxLineBytes
	if nonDuplicateBytes > hardLimit && nonDuplicateBytes > el.maxBytes*2 {
		return nil, fmt.Errorf("%w: event log %d bytes exceeds capacity limit %d", ErrCorrupt, nonDuplicateBytes, el.maxBytes)
	}
	if err := applyEventRepairs(repairs); err != nil {
		return nil, err
	}
	for name, lastAct := range activities {
		t := st.Tasks[name]
		if t != nil && (t.LastActivity == nil || lastAct.At.After(t.LastActivity.At)) {
			t.LastActivity = lastAct
		}
	}
	if maxObservedSeq >= st.NextSeq {
		st.NextSeq = maxObservedSeq + 1
	}
	return el, nil
}

func (el *eventLog) loadTaskSegments(tdir string, t *taskRecord, committedNextSeq uint64) ([]*eventSegmentMeta, uint64, *ActivityView, []eventRepair, error) {
	entries, err := os.ReadDir(tdir)
	if err != nil {
		return nil, 0, nil, nil, wrapStorageErr("read task event dir", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	essentialBySeq := make(map[uint64]eventRecord, len(t.Events))
	for _, e := range t.Events {
		essentialBySeq[e.Seq] = e
	}
	var (
		segs         []*eventSegmentMeta
		repairs      []eventRepair
		prevSeq      uint64
		prunedBefore uint64
		curRun       runmodel.RunID
		curEpoch     uint64
		lastAct      *ActivityView
		names        []string
	)
	if t.EventArchive != nil {
		prunedBefore = t.EventArchive.PrunedBeforeSeq
	}
	if t.Active != nil {
		curRun = t.Active.Spec.Run
		curEpoch = t.Active.Spec.GrantEpoch
	} else if t.LastRun != nil {
		curRun = t.LastRun.Spec.Run
		curEpoch = t.LastRun.Spec.GrantEpoch
	}
	for _, ent := range entries {
		name := ent.Name()
		if name == eventProbeName {
			p := filepath.Join(tdir, name)
			if fi, serr := os.Lstat(p); serr == nil && fi.Mode().IsRegular() && fi.Mode()&fs.ModeSymlink == 0 && fi.Size() == 0 {
				repairs = append(repairs, eventRepair{kind: repairRemoveFile, path: p})
				continue
			}
			return nil, 0, nil, nil, fmt.Errorf("%w: unexpected probe file in task event dir", ErrCorrupt)
		}
		if eventSegmentTmpPattern.MatchString(name) {
			// 旧记录迁移 writeDetachedSegments 写盘 rename 前崩溃会留下未提交 .tmp 临时段，安全清理。
			p := filepath.Join(tdir, name)
			fi, serr := os.Lstat(p)
			if serr != nil {
				return nil, 0, nil, nil, wrapStorageErr("stat temp event segment", serr)
			}
			if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				return nil, 0, nil, nil, fmt.Errorf("%w: temp event segment %q is not a regular file", ErrCorrupt, name)
			}
			repairs = append(repairs, eventRepair{kind: repairRemoveFile, path: p})
			continue
		}
		names = append(names, name)
	}
	for i, name := range names {
		isLast := i == len(names)-1
		m := eventSegmentPattern.FindStringSubmatch(name)
		if m == nil {
			return nil, 0, nil, nil, fmt.Errorf("%w: unexpected event segment %q for task %s", ErrCorrupt, name, t.ID)
		}
		expectedStart, err := strconv.ParseUint(m[1], 10, 64)
		if err != nil || expectedStart == 0 {
			return nil, 0, nil, nil, fmt.Errorf("%w: invalid segment seq %q", ErrCorrupt, name)
		}
		segPath := filepath.Join(tdir, name)
		fi, err := os.Lstat(segPath)
		if err != nil {
			return nil, 0, nil, nil, wrapStorageErr("stat event segment", err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return nil, 0, nil, nil, fmt.Errorf("%w: event segment %q is not a regular file", ErrCorrupt, name)
		}
		_, inEssential := essentialBySeq[expectedStart]
		canDropUnfinishedNewSeg := isLast &&
			expectedStart > prevSeq &&
			(prunedBefore == 0 || expectedStart > prunedBefore) &&
			(expectedStart >= committedNextSeq || inEssential)
		if fi.Size() == 0 {
			// 新段建文件后首写前崩溃会留下 0 字节文件；仅允许安全清理位于末尾的未提交新空段，
			// 中间空段或已提交段被清空必须 fail-closed 拒绝，不能静默吞掉历史。
			if !canDropUnfinishedNewSeg {
				return nil, 0, nil, nil, fmt.Errorf("%w: empty event segment %q", ErrCorrupt, name)
			}
			repairs = append(repairs, eventRepair{kind: repairRemoveFile, path: segPath})
			continue
		}
		scan, err := el.scanSegmentFile(t.ID, name, segPath, fi.Size(), expectedStart, prevSeq, essentialBySeq, curRun, curEpoch)
		if err != nil {
			return nil, 0, nil, nil, err
		}
		if scan.torn && !isLast {
			return nil, 0, nil, nil, fmt.Errorf("%w: torn tail in non-final event segment %q", ErrCorrupt, name)
		}
		if scan.empty {
			if !scan.torn || !canDropUnfinishedNewSeg {
				return nil, 0, nil, nil, fmt.Errorf("%w: event segment %q contains no records", ErrCorrupt, name)
			}
			repairs = append(repairs, eventRepair{kind: repairRemoveFile, path: segPath})
			continue
		}
		meta := scan.meta
		// 若该段全部事件均已提交归档淘汰，清理崩溃残留的孤儿旧段文件。
		if prunedBefore > 0 && meta.maxSeq <= prunedBefore {
			repairs = append(repairs, eventRepair{kind: repairRemoveFile, path: segPath})
			continue
		}
		if prunedBefore > 0 && meta.startSeq <= prunedBefore {
			return nil, 0, nil, nil, fmt.Errorf("%w: event segment %q overlaps pruned_before_seq %d", ErrCorrupt, name, prunedBefore)
		}
		if scan.torn {
			// 仅末段存在未提交的尾部撕裂：保留全部完整有效前缀，待全目录校验通过后安全截尾。
			repairs = append(repairs, eventRepair{kind: repairTruncateFile, path: segPath, size: scan.validEnd})
		}
		prevSeq = meta.maxSeq
		segs = append(segs, meta)
		if scan.lastAct != nil && (lastAct == nil || scan.lastAct.At.After(lastAct.At)) {
			lastAct = scan.lastAct
		}
	}
	return segs, prevSeq, lastAct, repairs, nil
}

func sameEventRecord(a, b eventRecord) bool {
	return a.Seq == b.Seq &&
		a.Run == b.Run &&
		a.Epoch == b.Epoch &&
		a.Kind == b.Kind &&
		a.Command == b.Command &&
		sameReceipt(a.Tool, b.Tool) &&
		sameReceipt(a.Dispatch, b.Dispatch) &&
		a.Text == b.Text &&
		a.At.Equal(b.At)
}

// isPlausibleTornTail 判断未以换行终止的段尾残片是否符合掉电/短写留下的未提交写入特征：
// 要么是未刷入的全 0 尾块，要么是以 '{' 开头的单行 JSON 残片；若恰好仅丢了末尾 '\n' 而 JSON 完整，
// 则额外核验序号单调且不与 state.json 冲突，防止篡改数据被当作撕裂尾吞掉。
func isPlausibleTornTail(line []byte, expectedStart, lastSeq, count uint64, essentialBySeq map[uint64]eventRecord) bool {
	if len(line) == 0 {
		return false
	}
	allZero := true
	for _, b := range line {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return true
	}
	if line[0] != '{' {
		return false
	}
	var rec eventRecord
	if err := json.Unmarshal(bytes.TrimRight(line, "\x00"), &rec); err == nil {
		if rec.Seq == 0 || rec.Kind == "" {
			return false
		}
		if count == 0 {
			if rec.Seq != expectedStart {
				return false
			}
		} else if rec.Seq <= lastSeq {
			return false
		}
		if exist, dup := essentialBySeq[rec.Seq]; dup && !sameEventRecord(exist, rec) {
			return false
		}
	}
	return true
}

func (el *eventLog) scanSegmentFile(
	taskID, name, path string,
	size int64,
	expectedStart, prevSegMax uint64,
	essentialBySeq map[uint64]eventRecord,
	curRun runmodel.RunID,
	curEpoch uint64,
) (*segmentScan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, wrapStorageErr("open event segment", err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(io.LimitReader(f, size), 32<<10)
	var (
		count    uint64
		dupCount uint64
		firstSeq uint64
		lastSeq  uint64
		lastAct  *ActivityView
		validEnd int64
		index    []eventOffsetEntry
	)
	finish := func(torn bool) *segmentScan {
		metaSize := size
		if torn {
			metaSize = validEnd
		}
		return &segmentScan{
			meta: &eventSegmentMeta{
				taskID:         taskID,
				name:           name,
				path:           path,
				startSeq:       firstSeq,
				maxSeq:         lastSeq,
				count:          count,
				size:           metaSize,
				duplicateCount: dupCount,
				index:          index,
			},
			lastAct:  lastAct,
			validEnd: validEnd,
			torn:     torn,
			empty:    count == 0,
		}
	}
	for {
		line, terminated, err := readBoundedLine(r, el.maxLineBytes)
		if errors.Is(err, io.EOF) && len(line) == 0 {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if !terminated {
			if !isPlausibleTornTail(line, expectedStart, lastSeq, count, essentialBySeq) {
				return nil, fmt.Errorf("%w: decode event segment %s: unterminated corrupt tail", ErrCorrupt, name)
			}
			return finish(true), nil
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return nil, fmt.Errorf("%w: blank line in event segment %s", ErrCorrupt, name)
		}
		var rec eventRecord
		if uerr := json.Unmarshal(trimmed, &rec); uerr != nil {
			return nil, fmt.Errorf("%w: decode event segment %s: %v", ErrCorrupt, name, uerr)
		}
		if rec.Seq == 0 || rec.Kind == "" {
			return nil, fmt.Errorf("%w: invalid event record in segment %s", ErrCorrupt, name)
		}
		if count == 0 {
			if rec.Seq != expectedStart || rec.Seq <= prevSegMax {
				return nil, fmt.Errorf("%w: event segment %s start seq %d invalid (want %d, prev %d)", ErrCorrupt, name, rec.Seq, expectedStart, prevSegMax)
			}
			firstSeq = rec.Seq
		} else if rec.Seq <= lastSeq {
			return nil, fmt.Errorf("%w: event segment %s seq out of order (%d <= %d)", ErrCorrupt, name, rec.Seq, lastSeq)
		}
		if exist, dup := essentialBySeq[rec.Seq]; dup {
			if !sameEventRecord(exist, rec) {
				return nil, fmt.Errorf("%w: event segment %s seq %d conflicts with state.json", ErrCorrupt, name, rec.Seq)
			}
			dupCount++
		}
		validEnd += int64(len(line))
		if count == 0 || validEnd-int64(len(line))-index[len(index)-1].offset >= segmentIndexStrideBytes {
			index = append(index, eventOffsetEntry{seq: rec.Seq, offset: validEnd - int64(len(line))})
		}
		lastSeq = rec.Seq
		count++
		if curRun != "" && rec.Run == curRun && rec.Epoch == curEpoch && !rec.At.IsZero() {
			lastAct = &ActivityView{
				Kind:       rec.Kind,
				Run:        string(rec.Run),
				GrantEpoch: rec.Epoch,
				At:         rec.At,
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return finish(false), nil
}

// readBoundedLine 读取一行（含结尾 '\n'）；terminated 报告是否以 '\n' 正常终止。
func readBoundedLine(r *bufio.Reader, limit int64) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if int64(len(buf)+len(chunk)) > limit {
			return nil, false, fmt.Errorf("%w: event log line exceeds %d bytes", ErrCorrupt, limit)
		}
		buf = append(buf, chunk...)
		if err == nil {
			return buf, true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, len(chunk) > 0 && chunk[len(chunk)-1] == '\n', err
	}
}

func (el *eventLog) taskEventCount(taskID string) uint64 {
	var total uint64
	for _, s := range el.tasks[taskID] {
		total += s.count - s.duplicateCount
	}
	return total
}

func (el *eventLog) taskTotalBytes(taskID string) int64 {
	var total int64
	for _, s := range el.tasks[taskID] {
		total += s.size
	}
	return total
}

func (el *eventLog) snapshotTask(taskID string, afterSeq uint64) []eventSegmentSnap {
	segs := el.tasks[taskID]
	if len(segs) == 0 {
		return nil
	}
	var out []eventSegmentSnap
	for _, s := range segs {
		if s.maxSeq <= afterSeq {
			continue
		}
		offset, seq := s.locateOffset(afterSeq)
		out = append(out, eventSegmentSnap{
			path:           s.path,
			startSeq:       s.startSeq,
			maxSeq:         s.maxSeq,
			size:           s.size,
			startOffset:    offset,
			startOffsetSeq: seq,
		})
	}
	return out
}

func formatSegmentName(startSeq uint64) string {
	return fmt.Sprintf("seg-%020d.ndjson", startSeq)
}

func syncRegularFile(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return wrapStorageErr("stat event segment for sync", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: event segment is not a regular file", ErrCorrupt)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return wrapStorageErr("open event segment for sync", err)
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return wrapStorageErr("sync event segment", syncErr)
	}
	if closeErr != nil {
		return wrapStorageErr("close event segment after sync", closeErr)
	}
	return nil
}

// append 将单条事件紧凑追加到分段 NDJSON 日志，并按需滚动切分新段。调用方须已持有 Runtime.mu。
func (el *eventLog) append(taskID string, rec eventRecord) (bool, error) {
	if !idPattern.MatchString(taskID) {
		return false, fmt.Errorf("%w: invalid task id %q", ErrInvalid, taskID)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return false, fmt.Errorf("taskruntime: encode event: %w", err)
	}
	line = append(line, '\n')
	if int64(len(line)) > el.maxLineBytes {
		return false, fmt.Errorf("%w: encoded event %d bytes exceeds line limit %d", ErrLimit, len(line), el.maxLineBytes)
	}

	rootCreated, err := ensurePrivateDir(el.root)
	if err != nil {
		return false, err
	}
	if rootCreated {
		if err := filelock.SyncDir(filepath.Dir(el.root)); err != nil {
			return false, wrapStorageErr("sync state dir for events root", err)
		}
	}
	tdir := filepath.Join(el.root, taskID)
	taskCreated, err := ensurePrivateDir(tdir)
	if err != nil {
		return false, err
	}
	if taskCreated {
		if err := filelock.SyncDir(el.root); err != nil {
			return false, wrapStorageErr("sync events root dir", err)
		}
	}

	segs := el.tasks[taskID]
	var cur *eventSegmentMeta
	newSeg := false
	if len(segs) > 0 {
		last := segs[len(segs)-1]
		if rec.Seq <= last.maxSeq {
			return false, fmt.Errorf("%w: non-monotonic event seq %d <= %d", ErrCorrupt, rec.Seq, last.maxSeq)
		}
		if last.count > 0 && last.size+int64(len(line)) > el.segTargetBytes {
			if last.dirty {
				if err := syncRegularFile(last.path); err != nil {
					return false, err
				}
				last.dirty = false
				last.unsyncedBytes = 0
			}
			newSeg = true
		} else {
			cur = last
		}
	} else {
		newSeg = true
	}

	if newSeg {
		name := formatSegmentName(rec.Seq)
		cur = &eventSegmentMeta{
			taskID:   taskID,
			name:     name,
			path:     filepath.Join(tdir, name),
			startSeq: rec.Seq,
		}
	}

	if fi, err := os.Lstat(cur.path); err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return false, fmt.Errorf("%w: event segment %q is not a regular file", ErrCorrupt, cur.name)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, wrapStorageErr("stat event segment", err)
	}

	f, err := os.OpenFile(cur.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return false, wrapStorageErr("open event segment", err)
	}
	n, werr := f.Write(line)
	if werr != nil || n != len(line) {
		if newSeg {
			_ = f.Close()
			_ = os.Remove(cur.path)
		} else {
			if n > 0 {
				_ = f.Truncate(cur.size)
			}
			_ = f.Close()
		}
		if werr != nil {
			return false, wrapStorageErr("write event segment", werr)
		}
		return false, wrapStorageErr("write event segment", io.ErrShortWrite)
	}

	shouldSync := newSeg || rec.Tool != nil || cur.unsyncedBytes+int64(n) >= el.syncBatchBytes
	if shouldSync {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return false, wrapStorageErr("sync event segment", err)
		}
	}
	if err := f.Close(); err != nil {
		return false, wrapStorageErr("close event segment", err)
	}
	if newSeg {
		if err := filelock.SyncDir(tdir); err != nil {
			return false, wrapStorageErr("sync task event dir", err)
		}
	}

	cur.size += int64(n)
	cur.recordIndex(rec.Seq, cur.size-int64(n))
	cur.count++
	cur.maxSeq = rec.Seq
	if shouldSync {
		cur.dirty = false
		cur.unsyncedBytes = 0
	} else {
		cur.dirty = true
		cur.unsyncedBytes += int64(n)
	}
	if newSeg {
		el.tasks[taskID] = append(segs, cur)
	}
	el.totalBytes += int64(n)
	return el.totalBytes > el.maxBytes, nil
}

// syncDirty 在原子写 state.json 前把尚未 fsync 的活跃事件段刷盘。调用方须已持有 Runtime.mu。
func (el *eventLog) syncDirty() error {
	for _, segs := range el.tasks {
		for _, s := range segs {
			if !s.dirty {
				continue
			}
			if err := syncRegularFile(s.path); err != nil {
				return err
			}
			s.dirty = false
			s.unsyncedBytes = 0
		}
	}
	for dir := range el.pendingDirSyncs {
		if err := filelock.SyncDir(dir); err != nil {
			return wrapStorageErr("sync event dir", err)
		}
		delete(el.pendingDirSyncs, dir)
	}
	return nil
}

// selectPruneVictimsLocked 按最老段优先挑出需要淘汰的已封存旧段，始终保护活跃任务的当前最新段。
// 调用方须已持有 Runtime.mu。
func (el *eventLog) selectPruneVictimsLocked(activeTask string) []eventPruneVictim {
	if el.totalBytes <= el.maxBytes {
		return nil
	}
	type candidate struct {
		inactive bool
		seg      *eventSegmentMeta
	}
	var cands []candidate
	for tid, segs := range el.tasks {
		if len(segs) == 0 {
			continue
		}
		if tid == activeTask {
			// 始终保留当前活跃任务的最新活跃段，只淘汰已封存的更老段。
			for i := 0; i < len(segs)-1; i++ {
				cands = append(cands, candidate{inactive: false, seg: segs[i]})
			}
		} else {
			// 非活跃任务的旧段可按时间先后淘汰；若已有多段同样从最老段开始。
			for i := 0; i < len(segs); i++ {
				cands = append(cands, candidate{inactive: true, seg: segs[i]})
			}
		}
	}
	if len(cands) == 0 {
		return nil
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].inactive != cands[j].inactive {
			return cands[i].inactive
		}
		if cands[i].seg.startSeq != cands[j].seg.startSeq {
			return cands[i].seg.startSeq < cands[j].seg.startSeq
		}
		return cands[i].seg.taskID < cands[j].seg.taskID
	})
	needFree := el.totalBytes - el.maxBytes
	var (
		freed   int64
		victims []eventPruneVictim
	)
	for _, c := range cands {
		if freed >= needFree {
			break
		}
		victims = append(victims, eventPruneVictim{
			taskID: c.seg.taskID,
			path:   c.seg.path,
			dir:    filepath.Dir(c.seg.path),
			count:  c.seg.count - c.seg.duplicateCount,
			size:   c.seg.size,
			maxSeq: c.seg.maxSeq,
		})
		freed += c.seg.size
	}
	return victims
}

// detachVictimsLocked 在 state.json 持久化归档摘要成功后，从内存索引移除待删段。调用方须已持有 Runtime.mu。
func (el *eventLog) detachVictimsLocked(victims []eventPruneVictim) {
	if len(victims) == 0 {
		return
	}
	victimPaths := make(map[string]bool, len(victims))
	for _, v := range victims {
		victimPaths[v.path] = true
	}
	for tid, segs := range el.tasks {
		kept := segs[:0]
		for _, s := range segs {
			if victimPaths[s.path] {
				el.totalBytes -= s.size
				continue
			}
			kept = append(kept, s)
		}
		if len(kept) == 0 {
			delete(el.tasks, tid)
		} else {
			el.tasks[tid] = kept
		}
	}
	if el.totalBytes < 0 {
		el.totalBytes = 0
	}
}

// removeVictimsFiles 在释放 Runtime.mu 后持 pruneMu 写锁删除物理旧段文件并同步目录。
func (el *eventLog) removeVictimsFiles(victims []eventPruneVictim) {
	if len(victims) == 0 {
		return
	}
	el.pruneMu.Lock()
	defer el.pruneMu.Unlock()
	dirs := map[string]bool{}
	for _, v := range victims {
		_ = os.Remove(v.path)
		dirs[v.dir] = true
	}
	for dir := range dirs {
		_ = filelock.SyncDir(dir)
	}
}

// readPage 在调用方已持有 pruneMu.RLock() 时，将内存中的必要事件切片与磁盘分段事件快照做 2-way merge，
// 仅按需流式读取至多 limit+1 条，避免把整段历史全量载入内存。
func (el *eventLog) readPage(essential []eventRecord, snaps []eventSegmentSnap, afterSeq uint64, limit int) ([]EventView, uint64, bool, error) {
	// 最多只需要 limit+1 条分段事件即可确定本页和 HasMore。
	needStream := limit + 1
	stream := make([]eventRecord, 0, min(needStream, 64))
	for _, snap := range snaps {
		if len(stream) >= needStream {
			break
		}
		if err := el.readSegmentAfter(snap, afterSeq, needStream, &stream); err != nil {
			return nil, afterSeq, false, err
		}
	}

	out := make([]EventView, 0, min(limit, len(essential)+len(stream)))
	hasMore := false
	nextSeq := afterSeq
	i, j := 0, 0
	for i < len(essential) || j < len(stream) {
		var pick eventRecord
		switch {
		case i < len(essential) && j < len(stream):
			if essential[i].Seq < stream[j].Seq {
				pick = essential[i]
				i++
			} else if stream[j].Seq < essential[i].Seq {
				pick = stream[j]
				j++
			} else {
				// 极端崩溃迁移窗口下的幂等副本：去重保留一条。
				pick = essential[i]
				i++
				j++
			}
		case i < len(essential):
			pick = essential[i]
			i++
		default:
			pick = stream[j]
			j++
		}
		if pick.Seq <= afterSeq {
			continue
		}
		if len(out) == limit {
			hasMore = true
			break
		}
		out = append(out, eventView(pick))
		nextSeq = pick.Seq
	}
	return out, nextSeq, hasMore, nil
}

// countingReader 统计单次分页实际从分段文件读入的字节数，用于读放大回归验证。
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (el *eventLog) readSegmentAfter(snap eventSegmentSnap, afterSeq uint64, want int, dst *[]eventRecord) error {
	fi, err := os.Lstat(snap.path)
	if err != nil {
		return wrapStorageErr("stat event segment for read", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: event segment is not a regular file", ErrCorrupt)
	}
	if fi.Size() < snap.size {
		return fmt.Errorf("%w: event segment truncated (%d < %d)", ErrCorrupt, fi.Size(), snap.size)
	}
	if snap.size <= 0 || snap.startOffset >= snap.size {
		return nil
	}
	f, err := os.Open(snap.path)
	if err != nil {
		return wrapStorageErr("open event segment for read", err)
	}
	defer f.Close()
	if _, err := f.Seek(snap.startOffset, io.SeekStart); err != nil {
		return wrapStorageErr("seek event segment for read", err)
	}
	cf := &countingReader{r: io.LimitReader(f, snap.size-snap.startOffset)}
	defer func() { el.readBytes.Add(cf.n) }()
	r := bufio.NewReaderSize(cf, segmentReadBufBytes)
	var lastSeq uint64
	for len(*dst) < want {
		line, terminated, err := readBoundedLine(r, el.maxLineBytes)
		if errors.Is(err, io.EOF) && len(line) == 0 {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if !terminated {
			return fmt.Errorf("%w: unterminated line in event segment", ErrCorrupt)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return fmt.Errorf("%w: blank line in event segment", ErrCorrupt)
		}
		var rec eventRecord
		if uerr := json.Unmarshal(trimmed, &rec); uerr != nil {
			return fmt.Errorf("%w: decode event segment: %v", ErrCorrupt, uerr)
		}
		if rec.Seq == 0 || rec.Seq <= lastSeq {
			return fmt.Errorf("%w: event segment seq out of order", ErrCorrupt)
		}
		lastSeq = rec.Seq
		if rec.Seq > afterSeq {
			*dst = append(*dst, rec)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return nil
}

type taskLegacyMigrationPlan struct {
	taskID  string
	batches [][]eventRecord
	kept    []eventRecord
	dropped []uint64
}

type legacyMigrationRollback struct {
	prevDup map[*eventSegmentMeta]uint64
	added   []*eventSegmentMeta
}

func (r *legacyMigrationRollback) revert() {
	if r == nil {
		return
	}
	for s, prev := range r.prevDup {
		s.duplicateCount = prev
	}
	// 新写入的段文件已原子落盘，若后续 state.json 未提交，回滚时将其记为与旧 state.json 完全重复的副本，
	// 保证内存计数、预算核算与下次重启/重试幂等。
	for _, s := range r.added {
		s.duplicateCount = s.count
	}
}

func (el *eventLog) hasMigrationDuplicates() bool {
	for _, segs := range el.tasks {
		for _, s := range segs {
			if s.duplicateCount > 0 {
				return true
			}
		}
	}
	return false
}

// planLegacyMigrationLocked 纯只读规划每个任务的旧内联流式事件迁移方案（不写盘、不改内存）：
// - 已存在且内容完全一致的分段副本直接标记为 dropped（崩溃重入幂等）；
// - 落在已有段之前、两段间隙或末段之后的连续事件按槽位拆批，稍后经 writeDetachedSegments 原子写盘；
// - 所有必要事件、已归档序号之前、超单行上限或穿插在既有段区间内部的记录留在 state.json。
// 调用方须已持有 Runtime.mu。
func (el *eventLog) planLegacyMigrationLocked(st *persisted) ([]taskLegacyMigrationPlan, error) {
	taskIDs := make([]string, 0, len(st.Tasks))
	for id := range st.Tasks {
		taskIDs = append(taskIDs, id)
	}
	sort.Strings(taskIDs)

	var plans []taskLegacyMigrationPlan
	for _, id := range taskIDs {
		t := st.Tasks[id]
		if t == nil || len(t.Events) == 0 {
			continue
		}
		var (
			legacyStream []eventRecord
			kept         []eventRecord
		)
		for _, e := range t.Events {
			if isExecutorStreamEvent(e.Kind) {
				legacyStream = append(legacyStream, e)
			} else {
				kept = append(kept, e)
			}
		}
		if len(legacyStream) == 0 {
			continue
		}
		var prunedBefore uint64
		if t.EventArchive != nil {
			prunedBefore = t.EventArchive.PrunedBeforeSeq
		}
		segs := el.tasks[t.ID]
		needPresent := false
		for _, e := range legacyStream {
			if prunedBefore > 0 && e.Seq <= prunedBefore {
				continue
			}
			idx := sort.Search(len(segs), func(i int) bool { return segs[i].maxSeq >= e.Seq })
			if idx < len(segs) && e.Seq >= segs[idx].startSeq {
				needPresent = true
				break
			}
		}
		var present map[uint64]eventRecord
		if needPresent {
			var err error
			present, err = el.readTaskSegmentRecordsLocked(t.ID)
			if err != nil {
				return nil, err
			}
		}

		gapBatches := map[int][]eventRecord{}
		var dropped []uint64
		for _, e := range legacyStream {
			if prunedBefore > 0 && e.Seq <= prunedBefore {
				kept = append(kept, e)
				continue
			}
			rawLine, merr := json.Marshal(e)
			if merr != nil {
				return nil, fmt.Errorf("taskruntime: encode legacy event: %w", merr)
			}
			if int64(len(rawLine)+1) > el.maxLineBytes {
				kept = append(kept, e)
				continue
			}
			idx := sort.Search(len(segs), func(i int) bool { return segs[i].maxSeq >= e.Seq })
			if idx < len(segs) && e.Seq >= segs[idx].startSeq {
				if prev, ok := present[e.Seq]; ok && sameEventRecord(prev, e) {
					dropped = append(dropped, e.Seq)
					continue
				}
				kept = append(kept, e)
				continue
			}
			gapBatches[idx] = append(gapBatches[idx], e)
		}
		if len(gapBatches) == 0 && len(dropped) == 0 {
			continue
		}
		slots := make([]int, 0, len(gapBatches))
		for slot := range gapBatches {
			slots = append(slots, slot)
		}
		sort.Ints(slots)
		batches := make([][]eventRecord, 0, len(slots))
		for _, slot := range slots {
			batches = append(batches, gapBatches[slot])
		}
		sort.Slice(kept, func(i, j int) bool { return kept[i].Seq < kept[j].Seq })
		plans = append(plans, taskLegacyMigrationPlan{
			taskID:  t.ID,
			batches: batches,
			kept:    kept,
			dropped: dropped,
		})
	}
	return plans, nil
}

// applyLegacyMigrationPlansLocked 执行规划好的旧记录迁移，返回可用于 state.json 提交失败回滚的句柄。
// 调用方须已持有 Runtime.mu。
func (el *eventLog) applyLegacyMigrationPlansLocked(st *persisted, plans []taskLegacyMigrationPlan) (*legacyMigrationRollback, error) {
	if len(plans) == 0 {
		return nil, nil
	}
	rb := &legacyMigrationRollback{
		prevDup: map[*eventSegmentMeta]uint64{},
	}
	for _, plan := range plans {
		t := st.Tasks[plan.taskID]
		if t == nil {
			continue
		}
		if len(plan.batches) > 0 {
			for _, batch := range plan.batches {
				newSegs, err := el.writeDetachedSegments(plan.taskID, batch)
				if err != nil {
					rb.revert()
					return nil, err
				}
				el.tasks[plan.taskID] = append(el.tasks[plan.taskID], newSegs...)
				sort.Slice(el.tasks[plan.taskID], func(i, j int) bool {
					return el.tasks[plan.taskID][i].startSeq < el.tasks[plan.taskID][j].startSeq
				})
				for _, s := range newSegs {
					el.totalBytes += s.size
					rb.added = append(rb.added, s)
				}
			}
		}
		if len(plan.dropped) > 0 {
			segs := el.tasks[plan.taskID]
			for _, seq := range plan.dropped {
				idx := sort.Search(len(segs), func(i int) bool { return segs[i].maxSeq >= seq })
				if idx < len(segs) && seq >= segs[idx].startSeq {
					s := segs[idx]
					if _, saved := rb.prevDup[s]; !saved {
						rb.prevDup[s] = s.duplicateCount
					}
					if s.duplicateCount > 0 {
						s.duplicateCount--
					}
				}
			}
		}
		t.Events = plan.kept
	}
	if err := el.syncDirty(); err != nil {
		rb.revert()
		return nil, err
	}
	return rb, nil
}

// readTaskSegmentRecordsLocked 读取任务全部分段记录，仅用于崩溃迁移重入时的精确内容去重判定。
// 调用方须已持有 Runtime.mu。
func (el *eventLog) readTaskSegmentRecordsLocked(taskID string) (map[uint64]eventRecord, error) {
	out := make(map[uint64]eventRecord)
	for _, s := range el.tasks[taskID] {
		f, err := os.Open(s.path)
		if err != nil {
			return nil, wrapStorageErr("open event segment for migration check", err)
		}
		r := bufio.NewReaderSize(io.LimitReader(f, s.size), 32<<10)
		for {
			line, terminated, rerr := readBoundedLine(r, el.maxLineBytes)
			if errors.Is(rerr, io.EOF) && len(line) == 0 {
				break
			}
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				_ = f.Close()
				return nil, rerr
			}
			if !terminated {
				_ = f.Close()
				return nil, fmt.Errorf("%w: unterminated line in event segment %s", ErrCorrupt, s.name)
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				_ = f.Close()
				return nil, fmt.Errorf("%w: blank line in event segment %s", ErrCorrupt, s.name)
			}
			var rec eventRecord
			if uerr := json.Unmarshal(trimmed, &rec); uerr != nil {
				_ = f.Close()
				return nil, fmt.Errorf("%w: decode event segment %s: %v", ErrCorrupt, s.name, uerr)
			}
			out[rec.Seq] = rec
			if errors.Is(rerr, io.EOF) {
				break
			}
		}
		if err := f.Close(); err != nil {
			return nil, wrapStorageErr("close event segment after migration check", err)
		}
	}
	return out, nil
}

// writeDetachedSegments 将已按 Seq 严格升序排列的历史事件写成独立分段文件（用于迁出早于新段的老数据事件）。
func (el *eventLog) writeDetachedSegments(taskID string, events []eventRecord) ([]*eventSegmentMeta, error) {
	if len(events) == 0 {
		return nil, nil
	}
	rootCreated, err := ensurePrivateDir(el.root)
	if err != nil {
		return nil, err
	}
	if rootCreated {
		if err := filelock.SyncDir(filepath.Dir(el.root)); err != nil {
			return nil, wrapStorageErr("sync state dir for events root", err)
		}
	}
	tdir := filepath.Join(el.root, taskID)
	taskCreated, err := ensurePrivateDir(tdir)
	if err != nil {
		return nil, err
	}
	if taskCreated {
		if err := filelock.SyncDir(el.root); err != nil {
			return nil, wrapStorageErr("sync events root dir", err)
		}
	}
	var (
		out      []*eventSegmentMeta
		cur      *eventSegmentMeta
		buf      bytes.Buffer
		flushSeg = func() error {
			if cur == nil || buf.Len() == 0 {
				return nil
			}
			if fi, serr := os.Lstat(cur.path); serr == nil {
				if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
					return fmt.Errorf("%w: event segment %q is not a regular file", ErrCorrupt, cur.name)
				}
			} else if !errors.Is(serr, fs.ErrNotExist) {
				return wrapStorageErr("stat legacy event segment", serr)
			}
			tmp := cur.path + ".tmp"
			f, ferr := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
			if ferr != nil {
				return wrapStorageErr("write legacy event segment", ferr)
			}
			if _, werr := f.Write(buf.Bytes()); werr != nil {
				_ = f.Close()
				_ = os.Remove(tmp)
				return wrapStorageErr("write legacy event segment", werr)
			}
			if serr := f.Sync(); serr != nil {
				_ = f.Close()
				_ = os.Remove(tmp)
				return wrapStorageErr("sync legacy event segment", serr)
			}
			if cerr := f.Close(); cerr != nil {
				_ = os.Remove(tmp)
				return wrapStorageErr("close legacy event segment", cerr)
			}
			if rerr := os.Rename(tmp, cur.path); rerr != nil {
				_ = os.Remove(tmp)
				return wrapStorageErr("rename legacy event segment", rerr)
			}
			cur.size = int64(buf.Len())
			out = append(out, cur)
			cur = nil
			buf.Reset()
			return nil
		}
	)
	for _, rec := range events {
		line, err := json.Marshal(rec)
		if err != nil {
			return nil, fmt.Errorf("taskruntime: encode legacy event: %w", err)
		}
		line = append(line, '\n')
		if cur != nil && cur.count > 0 && int64(buf.Len()+len(line)) > el.segTargetBytes {
			if err := flushSeg(); err != nil {
				return nil, err
			}
		}
		if cur == nil {
			name := formatSegmentName(rec.Seq)
			cur = &eventSegmentMeta{
				taskID:   taskID,
				name:     name,
				path:     filepath.Join(tdir, name),
				startSeq: rec.Seq,
			}
		}
		lineOffset := int64(buf.Len())
		buf.Write(line)
		cur.recordIndex(rec.Seq, lineOffset)
		cur.count++
		cur.maxSeq = rec.Seq
	}
	if err := flushSeg(); err != nil {
		return nil, err
	}
	if err := filelock.SyncDir(tdir); err != nil {
		return nil, wrapStorageErr("sync task event dir after migration", err)
	}
	return out, nil
}
