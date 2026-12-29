package tui

import (
	"context"
	"sync"
	"time"

	"teda/internal/uiprotocol"
)

type snapshotLeases struct {
	mu     sync.Mutex
	closed bool
	refs   map[string]bool
}

func (l *snapshotLeases) track(ref string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.refs[ref] = true
	return true
}

func (l *snapshotLeases) forget(ref string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.refs, ref)
}

func (l *snapshotLeases) stop() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	refs := make([]string, 0, len(l.refs))
	for ref := range l.refs {
		refs = append(refs, ref)
	}
	l.refs = map[string]bool{}
	return refs
}

func releaseSnapshots(client caller, refs []string) {
	for _, ref := range refs {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var out uiprotocol.SessionReleaseOut
		_ = client.Call(ctx, uiprotocol.FuncSessionRelease, uiprotocol.SessionReleaseArgs{SnapshotRef: ref}, &out)
		cancel()
	}
}
