//go:build linux

package backend

import (
	"context"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWebResourceSnapshotCopyDoesNotHoldServiceLock(t *testing.T) {
	s := newWebTestServer(t)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	done := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		_, err := s.svc.snapshotWebResource(&resourceStartedReader{reader: reader, started: started}, 4, "file.txt")
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("copy never started")
	}
	ready := make(chan struct{})
	go func() { s.svc.mu.Lock(); s.svc.mu.Unlock(); close(ready) }()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("copy holds service mutex")
	}
	s.svc.Close()
	writer.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("closed store completed snapshot")
		}
	case <-time.After(time.Second):
		t.Fatal("snapshot failed to stop")
	}
}

func TestWebResourceHostCommandIsFixed(t *testing.T) {
	t.Setenv("PATH", "/untrusted")
	t.Setenv("BROWSER", "/untrusted-browser")
	t.Setenv("LD_PRELOAD", "/untrusted.so")
	t.Setenv("GIO_EXTRA_MODULES", "/untrusted")
	target := "https://example.invalid/?q=$(touch%20unsafe)&x=hello"
	command := hostResourceCommand(context.Background(), target)
	if command.Path != "/usr/bin/gio" || !reflect.DeepEqual(command.Args, []string{"/usr/bin/gio", "open", target}) {
		t.Fatalf("command %v", command)
	}
	for _, env := range command.Env {
		for _, bad := range []string{"BROWSER=", "LD_", "GIO_"} {
			if strings.HasPrefix(env, bad) {
				t.Fatal(env)
			}
		}
	}
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	if hostResourceAvailable() {
		t.Fatal("headless opener available")
	}
	if err := openHostResource(context.Background(), target); err == nil {
		t.Fatal("headless launch accepted")
	}
}

type resourceStartedReader struct {
	reader  io.Reader
	started chan struct{}
	once    sync.Once
}

func (r *resourceStartedReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	return r.reader.Read(p)
}
