//go:build linux || darwin

package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func writeHostFile(t *testing.T, path string, regs ...hostRegistration) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"registrations": regs})
	if err != nil {
		t.Fatal(err)
	}
	temp := path + ".new"
	if err := os.WriteFile(temp, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temp, path); err != nil {
		t.Fatal(err)
	}
}

func hostFixture(t *testing.T) (string, hostRegistration, HostIdentity) {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(parent, "private")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(private, "config.json")
	reg := hostRegistration{
		ID: "fixture", WorkspaceID: "workspace", ProjectID: "project", ProjectRoot: project,
		PermissionScope: "generation-1", ScorerVersion: "score-v1", Read: true, Collect: true,
		Labels: []HostLabels{{"bsp", "v1", "零售", "售后"}},
	}
	identity := HostIdentity{WorkspaceID: reg.WorkspaceID, ProjectID: reg.ProjectID, ProjectRoot: reg.ProjectRoot, PermissionScope: reg.PermissionScope}
	t.Setenv(HostConfigEnv, path)
	writeHostFile(t, path, reg)
	return path, reg, identity
}

func TestHostAccessAndGrantRetirement(t *testing.T) {
	ctx := context.Background()
	path, reg, identity := hostFixture(t)
	facts := sampleFacts()
	assertPage := func(who HostIdentity, count int, want error) {
		t.Helper()
		page, err := PageHost(ctx, who, 0, 100)
		if !errors.Is(err, want) || len(page) != count {
			t.Fatalf("page count %d, error %v; want %d, %v", len(page), err, count, want)
		}
	}
	t.Setenv(HostConfigEnv, "")
	if err := RecordHost(ctx, HostIdentity{}, facts...); err != nil {
		t.Fatal(err)
	}
	assertPage(identity, 0, ErrDisabled)
	t.Setenv(HostConfigEnv, path)
	for i := 0; i < 2; i++ {
		if err := RecordHost(ctx, identity, facts...); err != nil {
			t.Fatal(err)
		}
	}
	assertPage(identity, len(facts), nil)
	assertPage(HostIdentity{}, 0, ErrDenied)
	other := identity
	other.WorkspaceID = "different"
	assertPage(other, 0, ErrDenied)
	otherReg := reg
	otherReg.ID, otherReg.WorkspaceID = "different", other.WorkspaceID
	writeHostFile(t, path, reg, otherReg)
	if err := RecordHost(ctx, other, facts[0]); err != nil {
		t.Fatal(err)
	}
	assertPage(other, 1, nil)
	assertPage(identity, len(facts), nil)

	bad := *facts[0].Handling
	bad.Profession = "unregistered"
	rejected := facts[0]
	rejected.Handling = &bad
	if err := RecordHost(ctx, identity, rejected); !errors.Is(err, ErrDenied) {
		t.Fatalf("labels: %v", err)
	}
	readOnly := reg
	readOnly.Collect = false
	writeHostFile(t, path, readOnly, otherReg)
	assertPage(identity, len(facts), nil)
	if err := RecordHost(ctx, identity, facts[0]); !errors.Is(err, ErrDenied) {
		t.Fatalf("read-only: %v", err)
	}
	writeHostFile(t, path, reg, otherReg)
	if err := RecordHost(ctx, identity, facts[0]); !errors.Is(err, ErrDenied) {
		t.Fatalf("write restored: %v", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	assertPage(identity, 0, ErrDenied)
	writeHostFile(t, path, reg, otherReg)
	assertPage(identity, 0, ErrDenied)
	assertPage(other, 0, ErrDenied)
	reg.PermissionScope = "generation-2"
	reg.Read = false
	writeHostFile(t, path, reg)
	if err := RecordHost(ctx, identity, facts[0]); !errors.Is(err, ErrDenied) {
		t.Fatalf("old generation: %v", err)
	}
	identity.PermissionScope = reg.PermissionScope
	if err := RecordHost(ctx, identity, facts[0]); err != nil {
		t.Fatal(err)
	}
	assertPage(identity, 0, ErrDenied)
	reg.Read = true
	writeHostFile(t, path, reg)
	assertPage(identity, 1, nil)
}

func TestHostRejectsProtectedPathsAndLinks(t *testing.T) {
	ctx := context.Background()
	path, _, identity := hostFixture(t)
	facts := sampleFacts()
	overlap := identity
	overlap.ReadRoots = []string{filepath.Dir(path)}
	if err := RecordHost(ctx, overlap, facts[0]); !errors.Is(err, ErrInvalid) {
		t.Fatalf("overlap: %v", err)
	}
	for _, method := range []func(string, string) error{os.Symlink, os.Link} {
		alias := filepath.Join(filepath.Dir(path), "alias.json")
		if err := method(path, alias); err != nil {
			t.Fatal(err)
		}
		t.Setenv(HostConfigEnv, alias)
		if err := RecordHost(ctx, identity, facts[0]); !errors.Is(err, ErrInvalid) {
			t.Fatalf("alias: %v", err)
		}
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(HostConfigEnv, path)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := RecordHost(ctx, identity, facts[0]); !errors.Is(err, ErrInvalid) {
		t.Fatalf("mode: %v", err)
	}
}

func TestHostWindowReadOnlyFixedWatermarkAndGrantIdentity(t *testing.T) {
	ctx := context.Background()
	path, reg, identity := hostFixture(t)
	identity.PermissionScope = ""
	dir := filepath.Dir(path)
	assertFiles := func(want int) {
		t.Helper()
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != want {
			t.Fatalf("unexpected files from feedback read: %+v, %v", files, err)
		}
	}
	if _, err := PageHostWindow(ctx, identity, "", 0, nil, 1); !errors.Is(err, ErrNotReady) {
		t.Fatalf("missing database was not distinguished from revoked grant: %v", err)
	}
	assertFiles(1)

	facts := sampleFacts()
	if err := RecordHost(ctx, identity, facts[:2]...); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(grantStatePath(path))
	if err != nil {
		t.Fatal(err)
	}
	first, err := PageHostWindow(ctx, identity, "", 0, nil, 1)
	if err != nil || !first.HasMore || first.NextSeq != 1 || first.ThroughSeq != 2 || first.Binding == "" {
		t.Fatalf("initial window: %+v, %v", first, err)
	}
	if err := RecordHost(ctx, identity, facts[2:]...); err != nil {
		t.Fatal(err)
	}
	after, err := PageHostWindow(ctx, identity, first.Binding, first.NextSeq, &first.ThroughSeq, 10)
	if err != nil || after.Binding != first.Binding || after.HasMore || after.NextSeq != 2 || len(after.Receipts) != 1 {
		t.Fatalf("fixed window expanded: %+v, %v", after, err)
	}
	unchanged, err := os.Stat(grantStatePath(path))
	if err != nil || !os.SameFile(before, unchanged) || !before.ModTime().Equal(unchanged.ModTime()) {
		t.Fatalf("read rewrote grant ledger: %v", err)
	}
	if _, err := PageHostWindow(ctx, identity, "", first.NextSeq, &first.ThroughSeq, 10); !errors.Is(err, ErrWindow) {
		t.Fatalf("numeric cursor without grant binding accepted: %v", err)
	}
	withdrawn := reg
	withdrawn.Read = false
	writeHostFile(t, path, withdrawn)
	if _, err := PageHostWindow(ctx, identity, first.Binding, 1, nil, 10); !errors.Is(err, ErrDenied) {
		t.Fatalf("withdrawn read permission accepted: %v", err)
	}
	afterWithdrawal, err := os.Stat(grantStatePath(path))
	if err != nil || !os.SameFile(unchanged, afterWithdrawal) || !unchanged.ModTime().Equal(afterWithdrawal.ModTime()) {
		t.Fatalf("denied observation wrote grant ledger: %v", err)
	}
	if err := RecordHost(ctx, identity, facts[0]); err != nil {
		t.Fatal(err)
	}
	writeHostFile(t, path, reg)
	if _, err := PageHostWindow(ctx, identity, "", 0, nil, 10); !errors.Is(err, ErrDenied) {
		t.Fatalf("restored retired grant accepted: %v", err)
	}
	reg.PermissionScope = "generation-2"
	writeHostFile(t, path, reg)
	if err := RecordHost(ctx, identity, facts[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := PageHostWindow(ctx, identity, first.Binding, 1, nil, 10); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("old binding accepted by replacement grant: %v", err)
	}
	current, err := PageHostWindow(ctx, identity, "", 0, nil, 10)
	if err != nil || current.Binding == first.Binding || len(current.Receipts) != 1 {
		t.Fatalf("replacement grant did not establish separate source: %+v, %v", current, err)
	}
}

func TestHostGrantLockBoundsWaitAndPreservesRevocation(t *testing.T) {
	path, reg, identity := hostFixture(t)
	if _, err := LookupHost(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(grantStatePath(path)+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	reg.Collect = false
	writeHostFile(t, path, reg)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	for _, ctx := range []context.Context{ctx, t.Context()} {
		start := time.Now()
		err := RecordHost(ctx, identity, sampleFacts()[0])
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) >= time.Second {
			t.Fatalf("locked grants must fail closed within the wait budget: %v", err)
		}
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := RecordHost(t.Context(), identity, sampleFacts()[0]); !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked write after releasing the lock: %v", err)
	}
	if _, err := PageHost(t.Context(), identity, 0, 1); !errors.Is(err, ErrNotReady) {
		t.Fatalf("blocked writes must leave no database: %v", err)
	}
}

func TestHostSQLiteContentionFailsClosed(t *testing.T) {
	path, reg, identity := hostFixture(t)
	facts := sampleFacts()
	if err := RecordHost(t.Context(), identity, facts[0]); err != nil {
		t.Fatal(err)
	}
	store, err := openGrant(t.Context(), path, identity, reg, Write)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tx, err := store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := RecordHost(ctx, identity, facts[1]); !errors.Is(err, ErrInvalid) || ctx.Err() != nil {
		t.Fatalf("SQLite contention must fail within the host write budget: %v", err)
	}
	reg.Collect = false
	writeHostFile(t, path, reg)
	grant, err := LookupHost(t.Context(), identity)
	if err != nil || grant.Collect || !grant.Read {
		t.Fatalf("held SQLite transaction must not prevent revocation: %+v, %v", grant, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := RecordHost(t.Context(), identity, facts[1]); !errors.Is(err, ErrDenied) {
		t.Fatalf("write after revoking while SQLite was occupied: %v", err)
	}
	rows, err := PageHost(t.Context(), identity, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].Fact.EventID != facts[0].EventID {
		t.Fatalf("contention or revocation changed receipts: %+v, %v", rows, err)
	}
}
