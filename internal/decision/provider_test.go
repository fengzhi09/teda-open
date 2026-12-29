package decision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func setDecisionConfigDir(t *testing.T) (home, dir string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Valen host integration uses Linux and XDG")
	}
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	dir = filepath.Join(home, ".config", "teda")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return home, dir
}

func writeDecisionConfig(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, decisionConfigName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestModelProviderConfig(t *testing.T) {
	_, dir := setDecisionConfigDir(t)
	if provider, err := loadModelProvider(); err != nil || provider != providerValen {
		t.Fatalf("missing config = %q, %v", provider, err)
	}
	writeDecisionConfig(t, dir, `{"provider":"valen"}`)
	if provider, err := loadModelProvider(); err != nil || provider != providerValen {
		t.Fatalf("default config = %q, %v", provider, err)
	}

	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir = filepath.Join(xdg, "teda")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDecisionConfig(t, dir, `{"provider":"valen"}`)
	if provider, err := loadModelProvider(); err != nil || provider != providerValen {
		t.Fatalf("XDG config = %q, %v", provider, err)
	}

	for _, input := range []string{
		"null", "{}", `{"provider":null}`, `{"provider":"unknown"}`,
		`{"Provider":"valen"}`, `{"provider":"valen","path":"other.py"}`,
		`{"provider":"valen","provider":"valen"}`, `{"provider":"valen"} {}`,
	} {
		writeDecisionConfig(t, dir, input)
		var engine Engine
		result, err := engine.Propose(context.Background(), validSampleInput())
		engine.Close()
		if !errors.Is(err, ErrUnavailable) || result.Provider != "" || result.Answers != nil {
			t.Errorf("config %s returned %+v, %v", input, result, err)
		}
	}

	path := filepath.Join(dir, decisionConfigName)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing.json"), path); err != nil {
		t.Fatal(err)
	}
	if provider, err := loadModelProvider(); !errors.Is(err, ErrUnavailable) || provider != "" {
		t.Errorf("symlink config = %q, %v", provider, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeDecisionConfig(t, dir, `{"provider":"valen"}`)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if provider, err := loadModelProvider(); !errors.Is(err, ErrUnavailable) || provider != "" {
		t.Errorf("public config = %q, %v", provider, err)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative/config")
	if provider, err := loadModelProvider(); !errors.Is(err, ErrUnavailable) || provider != "" {
		t.Errorf("relative XDG config = %q, %v", provider, err)
	}
}

func TestValenEngineWorkerReuseAndRefusal(t *testing.T) {
	home, dir := setDecisionConfigDir(t)
	if _, err := os.Stat(valenPythonBin); err != nil {
		t.Skipf("Valen Python runtime: %v", err)
	}
	writeDecisionConfig(t, dir, `{"provider":"valen"}`)
	t.Setenv("PYTHONPATH", "/untrusted")
	t.Setenv("TEDA_BACKEND_TOKEN", "parent-secret")
	t.Setenv("HTTPS_PROXY", "http://untrusted.invalid")
	e := &Engine{local: worker{script: `
import json, os, stat, sys

for line in sys.stdin:
    request = json.loads(line)
    if request["state"] == "reject":
        print('{"error":"context_length_exceeded"}')
    elif request["state"] == "unavailable":
        print('{"error":"runtime_unavailable"}')
    elif request["state"] == "unrecognized":
        print('{"error":"private-output"}')
    else:
        work = os.getcwd()
        assert sys.flags.isolated and sys.dont_write_bytecode
        assert os.environ["HOME"] == work and stat.S_IMODE(os.stat(work).st_mode) == 0o700
        assert os.environ["HF_HOME"] == os.path.join(work, "huggingface")
        assert os.environ["XDG_CACHE_HOME"] == os.path.join(work, "cache")
        assert os.environ["HF_HUB_OFFLINE"] == "1"
        assert os.environ["CUDA_VISIBLE_DEVICES"] == "0"
        assert not {"PYTHONPATH", "TEDA_BACKEND_TOKEN", "HTTPS_PROXY"} & os.environ.keys()
        assert sys.argv[1] == os.path.join(request["state"], ".local/lib/python3.12/site-packages")
        assert sys.argv[2] == os.path.join(request["state"], ".local/share/teda/valen/dc9d3924ae3f129264b89ee6ce18ec30c8defb73")
        answers = {"route": {"distribution": {"a": 0.4, "b": 0.6}}}
        print(json.dumps({"answers": answers}))
`}}
	defer e.Close()

	in := sampleChoiceInput(home)
	in.Questions = map[string]Question{"route": in.Questions["q_choice"]}
	res, err := e.Propose(context.Background(), in)
	if err != nil || res.Provider != "valen" ||
		res.Model != "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73" ||
		res.Answers["route"].Distribution["b"] != 0.6 {
		t.Fatalf("Valen proposal = %+v, %v", res, err)
	}
	if !IsLocalGeneralModel(res.Provider, res.Model) || !IsLocalGeneralModelID(res.Model) ||
		IsLocalGeneralModel("unknown", res.Model) || IsLocalGeneralModelID("Valen-Team/Valen-Decision-1.5-0.8B") {
		t.Fatal("Valen identity check did not match the pinned provider and revision")
	}
	started := currentProcSnapshot(&e.local)
	if started == nil {
		t.Fatal("Valen process did not stay warm")
	}
	writeDecisionConfig(t, dir, `{"provider":"unknown"}`)
	res, err = e.Propose(context.Background(), in)
	if err != nil || res.Provider != "valen" || currentProcSnapshot(&e.local) != started {
		t.Fatalf("current engine must keep its provider and worker, got %+v, %v", res, err)
	}

	in.State = "reject"
	res, err = e.Propose(context.Background(), in)
	if !errors.Is(err, ErrInvalid) || res.Provider != "valen" || res.Answers != nil || currentProcSnapshot(&e.local) != started {
		t.Fatalf("context refusal = %+v, %v", res, err)
	}
	in.State = "unavailable"
	res, err = e.Propose(context.Background(), in)
	if !errors.Is(err, ErrUnavailable) || res.Provider != "valen" || res.Answers != nil || currentProcSnapshot(&e.local) != nil {
		t.Fatalf("runtime refusal = %+v, %v", res, err)
	}
	assertProcessReaped(t, started)
	if _, err := os.Stat(started.cmd.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Valen work directory remains after worker exit: %v", err)
	}

	in.State = "unrecognized"
	res, err = e.Propose(context.Background(), in)
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "private-output") || res.Answers != nil {
		t.Fatalf("unrecognized response = %+v, %v", res, err)
	}
}

func TestValenWorkerQueueLimit(t *testing.T) {
	w := worker{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := w.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	defer w.release()
	waiters := make(chan error, valenQueueLimit)
	for i := 0; i < valenQueueLimit; i++ {
		go func() {
			waiters <- w.acquire(ctx)
		}()
	}
	for {
		w.mu.Lock()
		count := w.waiting
		w.mu.Unlock()
		if count == valenQueueLimit {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker requests did not queue")
		case <-time.After(time.Millisecond):
		}
	}
	if err := w.acquire(ctx); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "queue is full") {
		t.Errorf("busy worker = %v", err)
	}
	cancel()
	for i := 0; i < valenQueueLimit; i++ {
		if err := <-waiters; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled waiter = %v", err)
		}
	}
}
