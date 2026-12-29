package verification

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"teda/internal/filelock"
	"teda/internal/goalcheck"
	"teda/internal/runmodel"
)

var evidenceToolVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,95}$`)

const criterionReceiptDomain = "teda.independent-criterion.v1\x00"

// EvidenceVerifier is a host registration for independently produced criterion receipts.
type EvidenceVerifier struct {
	ToolVersion string            `yaml:"tool_version"`
	Ref         string            `yaml:"ref"`
	PublicKey   string            `yaml:"public_key"`
	ReceiptDir  string            `yaml:"receipt_dir"`
	Checks      map[string]string `yaml:"checks"`
}

func (v EvidenceVerifier) Validate() error {
	if !goalcheck.ValidRequiredCheckID(v.Ref) || !evidenceToolVersion.MatchString(v.ToolVersion) || !filepath.IsAbs(v.ReceiptDir) || len(v.Checks) == 0 || len(v.Checks) > 32 {
		return fmt.Errorf("%w: invalid evidence verifier registration", ErrInvalid)
	}
	if _, err := v.publicKey(); err != nil {
		return err
	}
	for id, scope := range v.Checks {
		if !goalcheck.ValidRequiredCheckID(id) || scope == "" || strings.TrimSpace(scope) != scope || len(scope) > 1024 {
			return fmt.Errorf("%w: invalid registered check or scope", ErrInvalid)
		}
	}
	return nil
}

func (v EvidenceVerifier) publicKey() (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(v.PublicKey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: invalid evidence verifier key", ErrInvalid)
	}
	return ed25519.PublicKey(raw), nil
}

func (v EvidenceVerifier) Authorizes(check goalcheck.RequiredCheck) bool {
	return v.Ref == check.VerifierRef && v.Checks[check.ID] == check.Scope && check.Scope != "" && v.Validate() == nil
}

// Digest binds verifier identity, receipt location and the approved mapping. It exposes none of these inputs.
func (v EvidenceVerifier) Digest() string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type CriterionBinding = goalcheck.CriterionBinding

type CriterionReceipt struct {
	Binding           CriterionBinding `json:"binding"`
	Verdict           runmodel.Verdict `json:"verdict"`
	ObservationRef    string           `json:"observation_ref"`
	ObservationDigest string           `json:"observation_digest"`
	ObservedAt        time.Time        `json:"observed_at"`
	ExpiresAt         time.Time        `json:"expires_at"`
}

type SignedCriterionReceipt struct {
	Receipt   CriterionReceipt `json:"receipt"`
	Signature string           `json:"signature"`
}

func criterionReceiptPayload(receipt CriterionReceipt) []byte {
	raw, _ := json.Marshal(receipt)
	return append([]byte(criterionReceiptDomain), raw...)
}

// SignCriterionReceipt is for the registered independent verifier that produced the observation.
func SignCriterionReceipt(receipt CriterionReceipt, key ed25519.PrivateKey) (SignedCriterionReceipt, error) {
	if len(key) != ed25519.PrivateKeySize {
		return SignedCriterionReceipt{}, ErrInvalid
	}
	return SignedCriterionReceipt{
		Receipt: receipt, Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, criterionReceiptPayload(receipt))),
	}, nil
}

func CriterionReceiptFilename(binding CriterionBinding) (string, error) {
	if !candPattern.MatchString(binding.CandidateID) || !goalcheck.ValidRequiredCheckID(binding.CriterionID) {
		return "", ErrInvalid
	}
	raw, _ := json.Marshal(binding)
	sum := sha256.Sum256(raw)
	return binding.CandidateID + "-" + binding.CriterionID + "-" + hex.EncodeToString(sum[:16]) + ".json", nil
}

// ReadCriterionReceipt checks the signed binding against trusted runtime facts before returning an outcome.
func ReadCriterionReceipt(v EvidenceVerifier, expected CriterionBinding, notBefore, now time.Time) (CriterionReceipt, string, error) {
	if !v.Authorizes(goalcheck.RequiredCheck{ID: expected.CriterionID, Scope: expected.Scope, VerifierRef: expected.VerifierRef}) ||
		v.Digest() != expected.VerifierDigest || v.ToolVersion != expected.ToolVersion {
		return CriterionReceipt{}, "", ErrTampered
	}
	name, err := CriterionReceiptFilename(expected)
	if err != nil {
		return CriterionReceipt{}, "", err
	}
	f, fi, err := openVerifiedRegularFile(v.ReceiptDir, name)
	if err != nil {
		return CriterionReceipt{}, "", err
	}
	defer f.Close()
	const limit = 16 << 10
	if fi.Size() > limit {
		return CriterionReceipt{}, "", ErrTampered
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return CriterionReceipt{}, "", err
	}
	if len(raw) > limit {
		return CriterionReceipt{}, "", ErrTampered
	}
	var doc SignedCriterionReceipt
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return CriterionReceipt{}, "", ErrTampered
	}
	r := doc.Receipt
	key, _ := v.publicKey()
	sig, err := base64.StdEncoding.Strict().DecodeString(doc.Signature)
	if err != nil || !ed25519.Verify(key, criterionReceiptPayload(r), sig) || r.Binding != expected ||
		(r.Verdict != runmodel.VerdictVerified && r.Verdict != runmodel.VerdictRejected) ||
		!goalcheck.ValidRequiredCheckID(r.ObservationRef) || !IsSHA256Hex(r.ObservationDigest) ||
		notBefore.IsZero() || r.ObservedAt.Before(notBefore) || r.ObservedAt.After(now) || !r.ExpiresAt.After(now) {
		return CriterionReceipt{}, "", ErrTampered
	}
	sum := sha256.Sum256(raw)
	return r, hex.EncodeToString(sum[:]), nil
}

func completeCriterionBinding(b CriterionBinding) bool {
	return b.WorkspaceID != "" && b.ProjectRef != "" && b.GoalID != "" && b.SpecRevision > 0 &&
		b.DeliveryID != "" && b.DeliveryVersion > 0 && b.TaskID != "" && b.RunID != "" &&
		IsSHA256Hex(b.TreeDigest) && IsSHA256Hex(b.PatchDigest) && IsSHA256Hex(b.SnapshotDigest)
}

// ImportCriterionReceipt publishes a signed document atomically into a host-owned receipt directory.
func ImportCriterionReceipt(ctx context.Context, v EvidenceVerifier, projectRef string, data []byte, now time.Time) error {
	var doc SignedCriterionReceipt
	if len(data) > 16<<10 || json.Unmarshal(data, &doc) != nil {
		return ErrInvalid
	}
	r := doc.Receipt
	if !v.Authorizes(goalcheck.RequiredCheck{ID: r.Binding.CriterionID, Scope: r.Binding.Scope, VerifierRef: r.Binding.VerifierRef}) ||
		r.Binding.VerifierDigest != v.Digest() || r.Binding.ToolVersion != v.ToolVersion || r.Binding.ProjectRef != projectRef || !completeCriterionBinding(r.Binding) ||
		r.ObservedAt.IsZero() || r.ObservedAt.After(now) || !r.ExpiresAt.After(now) ||
		!goalcheck.ValidRequiredCheckID(r.ObservationRef) || !IsSHA256Hex(r.ObservationDigest) ||
		(r.Verdict != runmodel.VerdictVerified && r.Verdict != runmodel.VerdictRejected) {
		return ErrTampered
	}
	key, _ := v.publicKey()
	sig, err := base64.StdEncoding.Strict().DecodeString(doc.Signature)
	if err != nil || !ed25519.Verify(key, criterionReceiptPayload(r), sig) {
		return ErrTampered
	}
	name, err := CriterionReceiptFilename(r.Binding)
	if err != nil {
		return err
	}
	target := filepath.Join(v.ReceiptDir, name)
	lock, err := filelock.AcquireExclusive(ctx, target+".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	existing, _, err := openVerifiedRegularFile(v.ReceiptDir, name)
	if err == nil {
		previous := SignedCriterionReceipt{}
		decodeErr := json.NewDecoder(io.LimitReader(existing, 16<<10)).Decode(&previous)
		closeErr := existing.Close()
		if err := errors.Join(decodeErr, closeErr); err != nil {
			return err
		}
		if previous.Signature == doc.Signature {
			return nil
		}
		if previous.Receipt.Binding != r.Binding || !r.ObservedAt.After(previous.Receipt.ObservedAt) {
			return ErrTampered
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(v.ReceiptDir, ".criterion-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := errors.Join(json.NewEncoder(tmp).Encode(doc), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return err
	}
	return filelock.SyncDir(v.ReceiptDir)
}
