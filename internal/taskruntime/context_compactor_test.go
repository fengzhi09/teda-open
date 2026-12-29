package taskruntime

import (
	"strings"
	"testing"
)

func TestContextCompactor(t *testing.T) {
	t.Run("UnderCliffKeepsContentUnchangedAndOrdersPrefixFirst", func(t *testing.T) {
		in := []CompactionEntry{
			{ID: "dyn", Kind: "dynamic_recall", Content: " recalled-now "},
			{ID: "tool", Kind: "tool_output", Content: "line1\n" + strings.Repeat("raw ", 50), ExitCode: 0},
			{ID: "goal", Kind: "goal_baseline", Content: "goal facts"},
			{ID: "static", Kind: "static_contract", Content: "contract"},
			{ID: "turn", Kind: "turn", Content: "assistant turn"},
		}
		res := CompactContext(in, ProtectedWorkingSet{}, CompactionConfig{})
		if res.Compacted || res.FoldedCount != 0 || res.OriginalBytes != res.TotalBytes {
			t.Fatalf("under cliff must not fold: %+v", res)
		}
		wantOrder := []string{"static", "goal", "tool", "turn", "dyn"}
		for i, id := range wantOrder {
			if res.Entries[i].ID != id {
				t.Fatalf("order[%d]=%s want %s (%+v)", i, res.Entries[i].ID, id, res.Entries)
			}
		}
		if res.Entries[2].Content != in[1].Content {
			t.Fatalf("under cliff rewrote tool output content")
		}
	})

	t.Run("CliffFoldsOnlyOlderCleanOKToolOutputsPreservingProtectedAndErrors", func(t *testing.T) {
		verbose := strings.Repeat("verbose raw output line\n", 400)
		in := []CompactionEntry{
			{ID: "contract", Kind: "static_contract", Content: "static rules"},
			{ID: "err-tool", Kind: "tool_output", FilePath: "err.go", Content: verbose, ExitCode: 1, HasError: true, DiffSummary: "err diff"},
			{ID: "protected-flag", Kind: "tool_output", FilePath: "p.go", Content: verbose, ExitCode: 0, Protected: true},
			{ID: "active-file", Kind: "tool_output", FilePath: "active.go", Content: verbose, ExitCode: 0},
			{ID: "ok-old-1", Kind: "tool_output", FilePath: "a.go", Content: "$ go build ./...\n" + verbose, ExitCode: 0, DiffSummary: "a.go +10", ArtifactRef: "art-1"},
			{ID: "ok-old-2", Kind: "tool_output", FilePath: "b.go", Content: "$ go test ./...\n" + verbose, ExitCode: 0, DiffSummary: "b.go +2", ArtifactRef: "art-2"},
			{ID: "recent-ok", Kind: "tool_output", FilePath: "r.go", Content: verbose, ExitCode: 0},
		}
		res := CompactContext(in, ProtectedWorkingSet{
			Goal5W3H:           "who/what/why",
			AcceptanceCriteria: []string{"ac1"},
			ActiveFiles:        []string{"active.go"},
		}, CompactionConfig{TriggerBytes: 4096, TargetBytes: 2048, KeepRecent: 1})
		if !res.Compacted || res.FoldedCount != 2 {
			t.Fatalf("expected 2 folded old ok outputs, got FoldedCount=%d", res.FoldedCount)
		}
		byID := map[string]CompactionEntry{}
		for _, e := range res.Entries {
			byID[e.ID] = e
		}
		for _, id := range []string{"err-tool", "protected-flag", "active-file", "recent-ok"} {
			if byID[id].Content != verbose {
				t.Fatalf("%s must keep raw content", id)
			}
		}
		for _, id := range []string{"ok-old-1", "ok-old-2"} {
			got := byID[id]
			if strings.Contains(got.Content, "verbose raw output line\nverbose") || len(got.Content) > 200 {
				t.Fatalf("%s was not folded: %q", id, got.Content)
			}
		}
		folded1 := byID["ok-old-1"]
		if folded1.FilePath != "a.go" || folded1.ExitCode != 0 || folded1.DiffSummary != "a.go +10" || folded1.ArtifactRef != "art-1" ||
			!strings.Contains(folded1.Content, "go build ./...") {
			t.Fatalf("folded entry lost preserved fields: %+v", folded1)
		}
		if res.TotalBytes >= res.OriginalBytes {
			t.Fatalf("expected byte shrinkage: before=%d after=%d", res.OriginalBytes, res.TotalBytes)
		}
	})

	t.Run("ThreeConsecutiveReadsTriggerLivelockAndAutoProtection", func(t *testing.T) {
		verbose := strings.Repeat("file body\n", 600)
		in := []CompactionEntry{
			{ID: "t1", Kind: "tool_output", FilePath: "loop.go", Content: verbose, ExitCode: 0},
			{ID: "turn1", Kind: "turn", Content: "thinking"},
			{ID: "t2", Kind: "tool_output", FilePath: "loop.go", Content: verbose, ExitCode: 0},
			{ID: "turn2", Kind: "turn", Content: "thinking"},
			{ID: "t3", Kind: "tool_output", FilePath: "loop.go", Content: verbose, ExitCode: 0},
		}
		res := CompactContext(in, ProtectedWorkingSet{ActiveFiles: []string{"other.go"}}, CompactionConfig{TriggerBytes: 1024, TargetBytes: 512})
		if !res.LivelockDetected || len(res.LivelockFiles) != 1 || res.LivelockFiles[0] != "loop.go" {
			t.Fatalf("expected livelock on loop.go: %+v", res)
		}
		foundActive := false
		for _, f := range res.Protected.ActiveFiles {
			if f == "loop.go" {
				foundActive = true
			}
		}
		if !foundActive {
			t.Fatalf("livelock file not promoted into ProtectedWorkingSet: %+v", res.Protected)
		}
		for _, e := range res.Entries {
			if e.FilePath == "loop.go" && (!e.Protected || e.Content != verbose) {
				t.Fatalf("auto-protected livelock entry was folded: %+v", e)
			}
		}
	})
}
