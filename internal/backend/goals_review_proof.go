package backend

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"teda/internal/goalcheck"
)

const goalReviewLifetime = 30 * time.Minute

type goalReviewProof struct {
	RetestSelectionID         string   `json:"retest_selection_id,omitempty"`
	Purpose                   string   `json:"purpose"`
	Workspace                 string   `json:"workspace"`
	Expires                   string   `json:"expires"`
	PlanDigest                string   `json:"plan_digest,omitempty"`
	ManagedDigest             string   `json:"managed_digest,omitempty"`
	AssertionsDigest          string   `json:"assertions_digest,omitempty"`
	EffectivePolicy           string   `json:"effective_policy,omitempty"`
	ConfigRevision            string   `json:"config_revision,omitempty"`
	ProfileRef                string   `json:"profile_ref,omitempty"`
	WorkspaceRef              string   `json:"workspace_ref,omitempty"`
	VerifierRef               string   `json:"verifier_ref,omitempty"`
	VerifierDigest            string   `json:"verifier_digest,omitempty"`
	Agent                     string   `json:"agent,omitempty"`
	Model                     string   `json:"model,omitempty"`
	ModelRef                  string   `json:"model_ref,omitempty"`
	Isolation                 string   `json:"isolation,omitempty"`
	ArtifactPlatforms         []string `json:"artifact_platforms,omitempty"`
	ArtifactPlatformsSet      bool     `json:"artifact_platforms_set,omitempty"`
	ArtifactPlatformsDeclared bool     `json:"artifact_platforms_declared,omitempty"`
	GoalID                    string   `json:"goal_id,omitempty"`
	ArtifactFactsDigest       string   `json:"artifact_facts_digest,omitempty"`
	BaselinePresetDigest      string   `json:"baseline_preset_digest,omitempty"`

	Maintenance *goalMaintenanceProof `json:"maintenance,omitempty"`
}

func (s *Service) goalReviewDomain() string {
	return shortHash("goal-review:", s.boardWorkspaceID()+"\x00"+s.reviewedGoalRoot(), 32)
}

func (s *Service) issueGoalReviewProof(p goalReviewProof, shared bool) string {
	key := s.goalReviewKey[:]
	if shared {
		key = s.readSharedGoalReviewKey()
		if key == nil {
			return ""
		}
	}
	p.Workspace = s.goalReviewDomain()
	if p.Expires == "" {
		p.Expires = stamp(time.Now().UTC().Add(goalReviewLifetime))
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) readGoalReviewProof(token, purpose string) (goalReviewProof, bool) {
	var p goalReviewProof
	if len(token) > 4096 {
		return p, false
	}
	payload, tag, ok := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	sig, tagErr := base64.RawURLEncoding.DecodeString(tag)
	if !ok || err != nil || tagErr != nil || len(sig) != sha256.Size {
		return p, false
	}
	matches := func(key []byte) bool {
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write(raw)
		return hmac.Equal(sig, mac.Sum(nil))
	}
	if !matches(s.goalReviewKey[:]) {
		key := s.readSharedGoalReviewKey()
		if key == nil || !matches(key) {
			return p, false
		}
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.Purpose != purpose || p.Workspace != s.goalReviewDomain() {
		return goalReviewProof{}, false
	}
	return p, true
}

func goalReviewProofFresh(p goalReviewProof) bool {
	expires, err := time.Parse(time.RFC3339Nano, p.Expires)
	return err == nil && time.Now().Before(expires)
}

func managedGoalAssertionDigest(in []WebManagedAssertion) string {
	if len(in) == 0 {
		return ""
	}
	raw := make([]goalcheck.Assertion, len(in))
	for i, a := range in {
		raw[i] = goalcheck.Assertion{Kind: a.Kind, Name: a.Name, Path: a.Path, Text: a.Text, JSONPath: a.JSONPath, Value: a.Value}
	}
	return goalReviewAssertionDigest(raw)
}

func goalReviewAssertionDigest(in []goalcheck.Assertion) string {
	if len(in) == 0 || goalcheck.ValidateAssertions(in) != nil {
		return ""
	}
	spec, err := goalcheck.Spec(in)
	if err != nil {
		return ""
	}
	return shortHash("assertions:", spec, 32)
}

func (s *Service) proveManagedGoalPreflight(out WebManagedPreflightOut, req WebManagedPreflightRequest) string {
	assertions := managedGoalAssertionDigest(req.Assertions)
	if !out.Ready || out.WorkspaceID != s.boardWorkspaceID() || out.PlanDigest == "" ||
		out.Agent == "" || out.Model == "" || out.Isolation == "" || assertions == "" {
		return ""
	}
	var configRev string
	if out.Running {
		configRev = out.ConfigRevision
		if configRev == "" {
			return ""
		}
	}
	return s.issueGoalReviewProof(goalReviewProof{
		Purpose: "preflight", ManagedDigest: out.PlanDigest, AssertionsDigest: assertions,
		ConfigRevision: configRev, Agent: out.Agent, Model: out.Model, ModelRef: out.ModelRef, Isolation: out.Isolation,
	}, true)
}

func (s *Service) proveManagedGoalPreparation(out WebManagedPrepareOut, req WebManagedPrepareRequest) string {
	if !out.Ready || !out.Registered || !out.Running || out.WorkspaceID != s.boardWorkspaceID() ||
		out.WorkspaceID != req.WorkspaceID || out.PlanDigest == "" || out.PlanDigest != req.PlanDigest ||
		out.ConfigRevision == "" || out.Agent == "" || out.Model == "" || out.Isolation == "" {
		return ""
	}
	return s.issueGoalReviewProof(goalReviewProof{
		Purpose: "preparation", ManagedDigest: out.PlanDigest, AssertionsDigest: managedGoalAssertionDigest(req.Assertions),
		ConfigRevision: out.ConfigRevision, Agent: out.Agent, Model: out.Model, Isolation: out.Isolation,
	}, true)
}

func (s *Service) sharedGoalReviewKeyDir(create bool) (string, bool) {
	base, err := filepath.Abs(s.boardStateBaseDir())
	if err != nil {
		return "", false
	}
	base, err = resolveReviewStatePath(base)
	if err != nil {
		return "", false
	}
	dir := filepath.Join(base, "goal-review-keys")
	for _, root := range append(append(slices.Clone(s.roots), s.skillRoots...), s.reviewedGoalRoot()) {
		if root == "" {
			continue
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil || filepath.IsLocal(rel) {
			return "", false
		}
	}
	if create && os.MkdirAll(base, 0o700) == nil {
		_ = os.Mkdir(dir, 0o700)
	}
	fi, err := os.Lstat(dir)
	return dir, err == nil && fi.IsDir() && fi.Mode().Perm() == 0o700
}

func resolveReviewStatePath(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return real, err
	}
	// Resolve the ancestors even when a new backend has no state directory yet.
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	parent, err := resolveReviewStatePath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func (s *Service) sharedGoalReviewKeyName() string {
	return shortHash("key-", s.goalReviewDomain(), 32)
}

func (s *Service) readSharedGoalReviewKey() []byte {
	dir, ok := s.sharedGoalReviewKeyDir(false)
	if !ok {
		return nil
	}
	path := filepath.Join(dir, s.sharedGoalReviewKeyName())
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 || fi.Size() != 32 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(fi, actual) {
		return nil
	}
	key, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil || len(key) != 32 {
		return nil
	}
	return key
}

func (s *Service) ensureSharedGoalReviewKey() {
	if s.readSharedGoalReviewKey() != nil {
		return
	}
	dir, ok := s.sharedGoalReviewKeyDir(true)
	if !ok {
		return
	}
	f, err := os.CreateTemp(dir, "new-key-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	_, writeErr := f.Write(key)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr == nil && syncErr == nil && closeErr == nil {
		// Link publishes the complete key without replacing a concurrent publisher's key.
		_ = os.Link(f.Name(), filepath.Join(dir, s.sharedGoalReviewKeyName()))
	}
}
