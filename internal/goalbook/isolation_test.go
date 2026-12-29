package goalbook

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCorruptAndSymlinkStateRejected(t *testing.T) {
	base := t.TempDir()
	decoy := filepath.Join(base, "decoy.txt")
	if err := os.WriteFile(decoy, []byte("decoy"), 0o600); err != nil {
		t.Fatalf("write decoy: %v", err)
	}

	d1 := filepath.Join(base, "ws-symlink-state")
	if err := os.MkdirAll(d1, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(decoy, filepath.Join(d1, "goalbook.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := Open(d1); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("symlinked state file must be rejected with ErrCorrupt, got %v", err)
	}

	d2 := filepath.Join(base, "ws-symlink-lock")
	if err := os.MkdirAll(d2, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(decoy, filepath.Join(d2, "goalbook.lock")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := Open(d2); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("symlinked lock file must be rejected with ErrCorrupt, got %v", err)
	}

	d3 := filepath.Join(base, "ws-schema")
	if err := os.MkdirAll(d3, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	bad := []byte(`{"schema_version":999,"store_seq":0,"topics":{},"goals":{},"commands":{}}`)
	if err := os.WriteFile(filepath.Join(d3, "goalbook.json"), bad, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(d3); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("schema mismatch must be rejected with ErrCorrupt, got %v", err)
	}

	d4 := filepath.Join(base, "ws-broken")
	if err := os.MkdirAll(d4, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(d4, "goalbook.json"), []byte(`{not json`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(d4); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("damaged state must be rejected with ErrCorrupt, got %v", err)
	}
}

func TestScoreWithoutDeliveryReference(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "ws"))
	top := mustTopic(t, s, "top-us", "T")
	g := mustGoal(t, s, "goal-us", top.ID, "G")
	val := 4.0
	if _, _, err := s.RecordScore(RecordScoreInput{
		GoalID: g.ID, RaterKind: RaterUser, Min: 0, Max: 5, Step: 1, Value: &val,
	}); err != nil {
		t.Fatalf("score without delivery reference: %v", err)
	}
	gg, err := s.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("get goal: %v", err)
	}
	if len(gg.Scores) != 1 {
		t.Fatalf("want one score, got %d", len(gg.Scores))
	}
	if gg.Scores[0].DeliveryID != "" || gg.Scores[0].DeliveryVersion != 0 {
		t.Fatalf("unbound score must keep empty delivery ref, got id=%q ver=%d", gg.Scores[0].DeliveryID, gg.Scores[0].DeliveryVersion)
	}
}
