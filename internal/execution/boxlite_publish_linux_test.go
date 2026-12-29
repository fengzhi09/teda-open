//go:build linux

package execution

import (
	"os"
	"path/filepath"
	"testing"

	"teda/internal/boxlite"
	"teda/internal/runmodel"
)

func TestBoxLitePublicationRecoveryBeforeAndAfterAtomicExchange(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	candidate := filepath.Join(dir, "candidate")
	for target, content := range map[string]string{work: "old", candidate: "exported"} {
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "evidence"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id := runmodel.RunIdentity{Task: "t-publication", Run: "r-publication", GrantEpoch: 1, Container: "teda-r-publication"}
	id.Dispatch = runmodel.DispatchFor(id.Task, id.Run, "execute")
	cfg := BoxLiteConfig{Records: filepath.Join(dir, "records")}
	publication, err := prepareBoxLitePublication(work, candidate)
	if err != nil {
		t.Fatal(err)
	}
	record := boxliteRecord{Identity: id, Command: "original-command", Report: boxlite.Report{Removed: true}, Publication: publication}
	if err := cfg.create(record); err != nil {
		t.Fatal(err)
	}
	inspect := func(want runmodel.ObservedState, content string) runmodel.Observation {
		t.Helper()
		reopened := BoxLiteConfig{Records: cfg.Records}
		obs, err := reopened.observe(id)
		body, readErr := os.ReadFile(filepath.Join(work, "evidence"))
		if err != nil || obs.State != want || readErr != nil || string(body) != content {
			t.Fatalf("observed=%+v err=%v target=%q read=%v", obs, err, body, readErr)
		}
		return obs
	}
	if obs := inspect(runmodel.ObservedUnknown, "old"); obs.Dispatch != nil {
		t.Fatalf("prepared publication was reported as completed: %+v", obs)
	}
	if err := publishBoxLiteCandidate(work, candidate); err != nil {
		t.Fatal(err)
	}
	if obs := inspect(runmodel.ObservedTerminated, "exported"); obs.Dispatch == nil || obs.Dispatch.ID != id.Dispatch || obs.Dispatch.Status != runmodel.DispatchReported {
		t.Fatalf("original exchange was not recovered: %+v", obs)
	}
	record.Publication = nil
	record.Closed = true
	record.DispatchStatus = runmodel.DispatchReported
	if err := cfg.save(record); err != nil {
		t.Fatal(err)
	}
	if obs := inspect(runmodel.ObservedTerminated, "exported"); obs.Dispatch != nil {
		t.Fatalf("legacy BoxLite receipt without evidence of publication was accepted: %+v", obs)
	}
}
