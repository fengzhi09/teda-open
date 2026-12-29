package verification

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVerifierDockerExitClassification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		body        string
		wantSkipped bool
	}{
		{"business_failure", "exit 1", false},
		{"docker_failure", "exit 125", true},
		{"cannot_invoke", "exit 126", true},
		{"entrypoint_missing", "exit 127", true},
		{"container_killed", "exit 137", true},
		{"client_killed", "kill -KILL $$", true},
		{"client_missing", "", true},
		{"deadline_exceeded", "exec sleep 10", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := k5Store(t)
			checks := k5Checks(t, map[string]string{"check.js": "process.exit(1)"})
			spec, _ := k5Prepare(t, s, "r-0123456789abcdef", checks, []string{"node", "/checks/check.js"})
			s.cfg.Docker = filepath.Join(t.TempDir(), "docker")
			if tc.body != "" {
				script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = run ]; then %s; fi\n", tc.body)
				if err := os.WriteFile(s.cfg.Docker, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "deadline_exceeded" {
				s.cfg.Timeout = 100 * time.Millisecond
			}
			for _, exitOnly := range []bool{false, true} {
				got := s.runCheck(context.Background(), spec, "check", nodeImage, spec.Spec.Verification.Argv, t.TempDir(), checks, exitOnly)
				if tc.name == "deadline_exceeded" && !strings.Contains(got.Skipped, "deadline exceeded") {
					t.Errorf("want timeout reason, got %+v", got)
				}
				if got.OK || (got.Skipped != "") != tc.wantSkipped {
					t.Errorf("exitOnly=%v: want infrastructure failure=%v, got %+v", exitOnly, tc.wantSkipped, got)
				}
			}
		})
	}
}
