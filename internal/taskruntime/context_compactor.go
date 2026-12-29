package taskruntime

import (
	"fmt"
	"slices"
	"strings"
)

const (
	CompactionKindStaticContract = "static_contract"
	CompactionKindGoalBaseline   = "goal_baseline"
	CompactionKindToolOutput     = "tool_output"
	CompactionKindTurn           = "turn"
	CompactionKindDynamicRecall  = "dynamic_recall"

	defaultCompactionTriggerBytes  = 48 * 1024
	defaultCompactionTargetBytes   = 24 * 1024
	defaultCompactionKeepRecent    = 2
	defaultCompactionLivelockReads = 3
	maxFoldedCommandSummaryBytes   = 120
)

type ProtectedWorkingSet struct {
	Goal5W3H           string
	AcceptanceCriteria []string
	ActiveFiles        []string
}

type CompactionEntry struct {
	ID          string
	Kind        string
	FilePath    string
	ExitCode    int
	HasError    bool
	DiffSummary string
	Content     string
	ArtifactRef string
	Protected   bool
}

type CompactionConfig struct {
	TriggerBytes      int
	TargetBytes       int
	KeepRecent        int
	LivelockThreshold int
}

type CompactionResult struct {
	Entries          []CompactionEntry
	Protected        ProtectedWorkingSet
	Compacted        bool
	FoldedCount      int
	OriginalBytes    int
	TotalBytes       int
	LivelockDetected bool
	LivelockFiles    []string
}

func CompactContext(entries []CompactionEntry, protected ProtectedWorkingSet, cfg CompactionConfig) CompactionResult {
	triggerBytes := cfg.TriggerBytes
	if triggerBytes <= 0 {
		triggerBytes = defaultCompactionTriggerBytes
	}
	targetBytes := cfg.TargetBytes
	if targetBytes <= 0 {
		targetBytes = defaultCompactionTargetBytes
	}
	keepRecent := cfg.KeepRecent
	if keepRecent <= 0 {
		keepRecent = defaultCompactionKeepRecent
	}
	livelockThreshold := cfg.LivelockThreshold
	if livelockThreshold <= 0 {
		livelockThreshold = defaultCompactionLivelockReads
	}

	outProtected := ProtectedWorkingSet{
		Goal5W3H:           protected.Goal5W3H,
		AcceptanceCriteria: slices.Clone(protected.AcceptanceCriteria),
		ActiveFiles:        slices.Clone(protected.ActiveFiles),
	}
	protectedFiles := make(map[string]bool, len(outProtected.ActiveFiles))
	for _, f := range outProtected.ActiveFiles {
		if f = strings.TrimSpace(f); f != "" {
			protectedFiles[f] = true
		}
	}

	livelockFiles := detectReadLivelock(entries, livelockThreshold)
	for _, f := range livelockFiles {
		if !protectedFiles[f] {
			protectedFiles[f] = true
			outProtected.ActiveFiles = append(outProtected.ActiveFiles, f)
		}
	}

	ordered := make([]CompactionEntry, len(entries))
	for i, e := range entries {
		if e.FilePath != "" && protectedFiles[e.FilePath] {
			e.Protected = true
		}
		ordered[i] = e
	}
	slices.SortStableFunc(ordered, func(a, b CompactionEntry) int {
		return compactionOrderRank(a.Kind) - compactionOrderRank(b.Kind)
	})

	originalBytes := compactionEntriesBytes(ordered)
	res := CompactionResult{
		Entries:          ordered,
		Protected:        outProtected,
		OriginalBytes:    originalBytes,
		TotalBytes:       originalBytes,
		LivelockDetected: len(livelockFiles) > 0,
		LivelockFiles:    livelockFiles,
	}
	if originalBytes < triggerBytes {
		return res
	}

	limit := len(ordered) - keepRecent
	currentBytes := originalBytes
	for i := 0; i < limit && currentBytes > targetBytes; i++ {
		e := &ordered[i]
		if e.Kind != CompactionKindToolOutput || e.Protected || e.ExitCode != 0 || e.HasError {
			continue
		}
		before := compactionEntryBytes(*e)
		e.Content = foldToolOutputContent(e.Content)
		currentBytes += compactionEntryBytes(*e) - before
		res.FoldedCount++
	}
	res.Compacted = res.FoldedCount > 0
	res.TotalBytes = currentBytes
	return res
}

func compactionOrderRank(kind string) int {
	switch kind {
	case CompactionKindStaticContract:
		return 0
	case CompactionKindGoalBaseline:
		return 1
	case CompactionKindDynamicRecall:
		return 3
	default:
		return 2
	}
}

func detectReadLivelock(entries []CompactionEntry, threshold int) []string {
	seen := make(map[string]bool)
	var lastFile string
	run := 0
	for _, e := range entries {
		if e.Kind != CompactionKindToolOutput || strings.TrimSpace(e.FilePath) == "" {
			continue
		}
		if e.FilePath == lastFile {
			run++
		} else {
			lastFile = e.FilePath
			run = 1
		}
		if run >= threshold {
			seen[e.FilePath] = true
		}
	}
	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	slices.Sort(files)
	return files
}

func compactionEntryBytes(e CompactionEntry) int {
	return len(e.ID) + len(e.Kind) + len(e.FilePath) + len(e.DiffSummary) + len(e.Content) + len(e.ArtifactRef)
}

func compactionEntriesBytes(entries []CompactionEntry) int {
	total := 0
	for _, e := range entries {
		total += compactionEntryBytes(e)
	}
	return total
}

func foldToolOutputContent(content string) string {
	summary := strings.TrimSpace(content)
	if idx := strings.IndexByte(summary, '\n'); idx >= 0 {
		summary = strings.TrimSpace(summary[:idx])
	}
	if len(summary) > maxFoldedCommandSummaryBytes {
		summary = strings.TrimSpace(summary[:maxFoldedCommandSummaryBytes]) + "..."
	}
	if summary == "" {
		summary = "ok"
	}
	return fmt.Sprintf("[folded ok tool_output] %s", summary)
}
