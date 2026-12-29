package resource

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ErrSuiteUnbound means the scope and its parent have never selected this capability.
var ErrSuiteUnbound = fmt.Errorf("%w: no suite binding in scope", ErrNotFound)

type SuiteBindingAction string

const (
	SuiteEnable    SuiteBindingAction = "enable"
	SuiteTrial     SuiteBindingAction = "trial"
	SuiteStopTrial SuiteBindingAction = "stop_trial"
	SuitePromote   SuiteBindingAction = "promote"
	SuiteUpgrade   SuiteBindingAction = "upgrade"
	SuiteRollback  SuiteBindingAction = "rollback"
)

type SuiteBindingRequest struct {
	CommandID              string                `json:"command_id,omitempty"`
	SubjectID              string                `json:"-"`
	Capability             string                `json:"capability"`
	Action                 SuiteBindingAction    `json:"action"`
	InstallationID         string                `json:"installation_id,omitempty"`
	ExpectedRevision       int                   `json:"expected_revision"`
	ExpectedParentRevision int                   `json:"expected_parent_revision,omitempty"`
	TrialUntil             time.Time             `json:"trial_until,omitempty"`
	Allow                  SuitePackageCheck     `json:"-"`
	CheckEntitlement       SuiteEntitlementCheck `json:"-"`
	Confirmation           string                `json:"confirmation,omitempty"`
	ReadTerms              SuiteTermsLookup      `json:"-"`
	Review                 SuiteChangeReview     `json:"-"`
}

type SuiteBindingState struct {
	Capability         string    `json:"capability"`
	Revision           int       `json:"revision"`
	ParentRevision     int       `json:"parent_revision,omitempty"`
	FormalInstallation string    `json:"formal_installation,omitempty"`
	TrialInstallation  string    `json:"trial_installation,omitempty"`
	TrialUntil         time.Time `json:"trial_until,omitempty"`
	FormalRevoked      bool      `json:"formal_revoked,omitempty"`
	TrialRevoked       bool      `json:"trial_revoked,omitempty"`
}

type SuiteBindingReceipt struct {
	ReceiptID string             `json:"receipt_id"`
	Action    SuiteBindingAction `json:"action"`
	State     SuiteBindingState  `json:"state"`
	CreatedAt time.Time          `json:"created_at"`
}

type SuiteBindingChange struct {
	ReceiptID string
	Action    SuiteBindingAction
}

func readSuiteBindingChange(ctx context.Context, q queryRower, caller Caller, installation *SuiteInstallation, stage string, revision int) (*SuiteBindingChange, error) {
	var change SuiteBindingChange
	err := q.QueryRowContext(ctx, `SELECT receipt_id, action FROM suite_binding_receipts
		WHERE workspace_id = ? AND store_id = ? AND brand_id = ? AND team_id = ? AND capability = ? AND revision = ?
		  AND ((? = 'formal' AND formal_installation = ?) OR (? = 'trial' AND trial_installation = ?))`,
		caller.WorkspaceID, installation.StoreID, installation.BrandID, installation.TeamID, installation.Version.Entry,
		revision, stage, installation.ID, stage, installation.ID).Scan(&change.ReceiptID, &change.Action)
	if err != nil {
		return nil, mapNoRows(err)
	}
	switch change.Action {
	case SuiteEnable, SuiteTrial, SuiteStopTrial, SuitePromote, SuiteUpgrade, SuiteRollback:
		return &change, nil
	default:
		return nil, ErrRevisionConflict
	}
}

func getSuiteBinding(ctx context.Context, q queryRower, caller Caller, capability string) (SuiteBindingState, error) {
	state := SuiteBindingState{Capability: capability}
	var deadline string
	err := q.QueryRowContext(ctx, `SELECT revision, formal_installation, trial_installation, trial_until FROM suite_bindings
		WHERE workspace_id = ? AND store_id = ? AND brand_id = ? AND team_id = ? AND capability = ?`,
		caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, capability).
		Scan(&state.Revision, &state.FormalInstallation, &state.TrialInstallation, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err == nil && deadline != "" {
		state.TrialUntil, err = time.Parse(time.RFC3339Nano, deadline)
	}
	return state, err
}

func (s *Service) GetSuiteBinding(ctx context.Context, caller Caller, capability string) (SuiteBindingState, error) {
	if err := requireSuiteAdmin(caller); err != nil {
		return SuiteBindingState{}, err
	}
	var state SuiteBindingState
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		state, err = getSuiteBinding(ctx, tx, caller, capability)
		if err != nil {
			return err
		}
		state.FormalRevoked, err = suiteInstallationRevoked(ctx, tx, state.FormalInstallation)
		if err != nil {
			return err
		}
		state.TrialRevoked, err = suiteInstallationRevoked(ctx, tx, state.TrialInstallation)
		if err != nil || caller.TeamID == "" || state.FormalInstallation != "" {
			return err
		}
		caller.TeamID = ""
		parent, err := getSuiteBinding(ctx, tx, caller, capability)
		state.ParentRevision = parent.Revision
		return err
	})
	return state, err
}

func (s *Service) ChangeSuiteBinding(ctx context.Context, caller Caller, req SuiteBindingRequest) (*SuiteBindingReceipt, error) {
	if err := requireSuiteAdmin(caller); err != nil {
		return nil, err
	}
	if err := validateIdentifier(req.Capability, "capability"); err != nil {
		return nil, err
	}
	digest, err := suiteBindingCommandDigest(req)
	if err != nil {
		return nil, err
	}
	var receipt *SuiteBindingReceipt
	err = s.withSuiteWrite(ctx, func(tx *sql.Tx) error {
		if req.CommandID != "" {
			prior, err := replaySuiteBinding(ctx, tx, caller, req, digest)
			if err != nil || prior != nil {
				receipt = prior
				return err
			}
		}
		now := time.Now().UTC()
		plan, err := s.prepareSuiteBinding(ctx, tx, caller, req, now)
		if err != nil {
			return err
		}
		if err := reviewSuiteChange(plan, req.Review); err != nil {
			return err
		}
		if plan.Target != nil {
			if err := checkSuiteEntitlement(ctx, caller, plan.Target.SuiteRelease, req.CheckEntitlement); err != nil {
				return err
			}
		}
		receipt = &SuiteBindingReceipt{ReceiptID: newReceiptID(), Action: req.Action, State: plan.Next, CreatedAt: now}
		if err := writeSuiteBinding(ctx, tx, caller, *receipt); err != nil || req.CommandID == "" {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO suite_binding_commands
			(workspace_id, store_id, brand_id, team_id, subject_id, command_id, request_digest, receipt_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID,
			req.SubjectID, req.CommandID, digest[:], receipt.ReceiptID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func suiteBindingCommandDigest(req SuiteBindingRequest) ([sha256.Size]byte, error) {
	if req.CommandID == "" {
		return [sha256.Size]byte{}, nil
	}
	if len(req.CommandID) > 160 {
		return [sha256.Size]byte{}, ErrInvalidArgument
	}
	req.Confirmation = ""
	req.TrialUntil = req.TrialUntil.UTC()
	data, err := json.Marshal(req)
	return sha256.Sum256(data), err
}

func replaySuiteBinding(ctx context.Context, tx *sql.Tx, caller Caller, req SuiteBindingRequest, digest [sha256.Size]byte) (*SuiteBindingReceipt, error) {
	var previous []byte
	var receiptID string
	err := tx.QueryRowContext(ctx, `SELECT request_digest, receipt_id FROM suite_binding_commands
		WHERE workspace_id = ? AND store_id = ? AND brand_id = ? AND team_id = ? AND subject_id = ? AND command_id = ?`,
		caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, req.SubjectID, req.CommandID).Scan(&previous, &receiptID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(previous, digest[:]) {
		return nil, ErrRevisionConflict
	}
	return getSuiteBindingReceipt(ctx, tx, caller, receiptID)
}

// PreflightSuiteBinding reads and verifies a proposed transition without changing state.
func (s *Service) PreflightSuiteBinding(ctx context.Context, caller Caller, req SuiteBindingRequest) (SuiteChangePlan, error) {
	if err := requireSuiteAdmin(caller); err != nil {
		return SuiteChangePlan{}, err
	}
	if err := validateIdentifier(req.Capability, "capability"); err != nil {
		return SuiteChangePlan{}, err
	}
	if _, err := suiteBindingCommandDigest(req); err != nil {
		return SuiteChangePlan{}, err
	}
	var plan SuiteChangePlan
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		plan, err = s.prepareSuiteBinding(ctx, tx, caller, req, time.Now().UTC())
		return err
	})
	return plan, err
}

func (s *Service) prepareSuiteBinding(ctx context.Context, tx *sql.Tx, caller Caller, req SuiteBindingRequest, now time.Time) (SuiteChangePlan, error) {
	state, err := getSuiteBinding(ctx, tx, caller, req.Capability)
	if err != nil {
		return SuiteChangePlan{}, err
	}
	if state.Revision != req.ExpectedRevision {
		return SuiteChangePlan{}, ErrRevisionConflict
	}
	var parent SuiteBindingState
	if caller.TeamID != "" && state.FormalInstallation == "" {
		parentCaller := caller
		parentCaller.TeamID = ""
		parent, err = getSuiteBinding(ctx, tx, parentCaller, req.Capability)
		if err != nil {
			return SuiteChangePlan{}, err
		}
		if parent.Revision != req.ExpectedParentRevision {
			return SuiteChangePlan{}, ErrRevisionConflict
		}
	}
	plan := SuiteChangePlan{Action: string(req.Action), Scope: caller}
	if req.Action != SuiteStopTrial {
		i, err := suiteInstallation(ctx, tx, caller, req.InstallationID)
		if err != nil {
			return SuiteChangePlan{}, err
		}
		if i.TeamID != caller.TeamID || i.Version.Entry != req.Capability {
			return SuiteChangePlan{}, ErrForbidden
		}
		detail, refs, err := s.verifyInstallation(ctx, tx, caller, i, req.Allow)
		if err != nil {
			return SuiteChangePlan{}, err
		}
		if err := s.verifySuitePackages(ctx, tx, detail.ManifestRef, refs); err != nil {
			return SuiteChangePlan{}, err
		}
		plan, err = suiteChangePlan(ctx, caller, string(req.Action), detail, refs, i.ConfigRevision, req.ReadTerms)
		if err != nil {
			return SuiteChangePlan{}, err
		}
		previous := cmp.Or(state.FormalInstallation, parent.FormalInstallation)
		if req.Action == SuiteTrial && state.FormalInstallation == "" && parent.TrialInstallation != "" && now.Before(parent.TrialUntil) {
			previous = parent.TrialInstallation
		}
		if req.Action == SuiteTrial && state.TrialInstallation != "" && now.Before(state.TrialUntil) {
			previous = state.TrialInstallation
		}
		if previous != "" && previous != i.ID {
			if err := s.compareSuiteBinding(ctx, tx, caller, req.Allow, previous, &plan); err != nil {
				return SuiteChangePlan{}, err
			}
		}
	}
	plan.CommandID, plan.Current, plan.Parent = req.CommandID, state, parent
	plan.Next, err = s.transitionSuiteBinding(ctx, tx, caller, state, parent, req, now)
	plan.Next.Revision++
	return plan, err
}

func (s *Service) compareSuiteBinding(ctx context.Context, tx *sql.Tx, caller Caller, allow SuitePackageCheck, previous string, plan *SuiteChangePlan) error {
	i, err := scanInstallation(tx.QueryRowContext(ctx, installationSelect+` WHERE workspace_id = ? AND id = ?`, caller.WorkspaceID, previous))
	if err != nil {
		return err
	}
	plan.Previous = &i.Version
	plan.PreviousSource = i.Source
	if i.Source != plan.Target.ManifestRef.Source {
		plan.Reasons = append(plan.Reasons, "source_changed")
	}
	if i.Version.SuiteID != plan.Target.Version.SuiteID {
		plan.Reasons = append(plan.Reasons, "suite_changed")
	}
	if i.Version.PublisherID != plan.Target.Version.PublisherID {
		plan.Reasons = append(plan.Reasons, "publisher_changed")
	}
	if i.ConfigRevision != plan.ConfigRevision {
		plan.Reasons = append(plan.Reasons, "configuration_changed")
	}
	detail, err := s.inspectSuite(ctx, tx, caller, SuiteInspectRequest{Version: i.Version, Source: i.Source, Allow: allow})
	if errors.Is(err, ErrForbidden) || errors.Is(err, ErrDisabled) || errors.Is(err, ErrNotFound) {
		plan.Reasons = append(plan.Reasons, "previous_unavailable")
		return nil
	}
	if err != nil {
		return err
	}
	plan.PreviousBindings = detail.Manifest.Bindings
	plan.PreviousEffects = detail.Manifest.Effects
	plan.PreviousRequires = detail.Manifest.Requires
	target := plan.Target.Manifest
	if !sameSuiteValues(detail.Manifest.Bindings, target.Bindings) || !sameSuiteValues(detail.Manifest.Effects, target.Effects) ||
		!sameSuiteValues(detail.Manifest.Input, target.Input) || detail.Manifest.Output != target.Output ||
		detail.Manifest.Harness != target.Harness ||
		!sameSuiteValues(detail.Manifest.Verify.Evidence, target.Verify.Evidence) ||
		!sameSuiteValues(detail.Manifest.Verify.Checks, target.Verify.Checks) ||
		!slices.Equal(detail.Manifest.Requires, target.Requires) {
		plan.Reasons = append(plan.Reasons, "permissions_changed")
	}
	return nil
}

func sameSuiteValues(a, b []string) bool {
	aa, bb := slices.Clone(a), slices.Clone(b)
	slices.Sort(aa)
	slices.Sort(bb)
	return slices.Equal(slices.Compact(aa), slices.Compact(bb))
}

func (s *Service) transitionSuiteBinding(ctx context.Context, tx *sql.Tx, caller Caller, state, parent SuiteBindingState, req SuiteBindingRequest, now time.Time) (SuiteBindingState, error) {
	clearTrial := func() {
		state.TrialInstallation = ""
		state.TrialUntil = time.Time{}
	}
	if req.Action == SuiteStopTrial {
		if state.TrialInstallation == "" || req.InstallationID != "" {
			return state, ErrInvalidArgument
		}
		clearTrial()
		return state, nil
	}
	switch req.Action {
	case SuiteTrial:
		if !req.TrialUntil.After(now) || state.FormalInstallation == req.InstallationID {
			return state, ErrInvalidArgument
		}
		state.TrialInstallation = req.InstallationID
		state.TrialUntil = req.TrialUntil.UTC()
		return state, nil
	case SuiteEnable, SuitePromote, SuiteUpgrade:
		if state.TrialInstallation != req.InstallationID || !now.Before(state.TrialUntil) {
			return state, fmt.Errorf("%w: 目标没有有效试行", ErrRevisionConflict)
		}
		hasFormal := state.FormalInstallation != "" || parent.FormalInstallation != ""
		if (req.Action == SuiteEnable && hasFormal) || (req.Action == SuiteUpgrade && !hasFormal) {
			return state, ErrRevisionConflict
		}
	case SuiteRollback:
		history, err := queryCount(ctx, tx, `SELECT COUNT(*) FROM suite_binding_receipts
			WHERE workspace_id = ? AND store_id = ? AND brand_id = ? AND team_id = ? AND capability = ? AND formal_installation = ?`,
			caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, req.Capability, req.InstallationID)
		if err != nil {
			return state, err
		}
		if history == 0 || state.FormalInstallation == req.InstallationID {
			return state, ErrRevisionConflict
		}
	default:
		return state, ErrInvalidArgument
	}
	state.FormalInstallation = req.InstallationID
	clearTrial()
	return state, nil
}

func writeSuiteBinding(ctx context.Context, tx *sql.Tx, caller Caller, r SuiteBindingReceipt) error {
	next := r.State
	deadline := ""
	if !next.TrialUntil.IsZero() {
		deadline = next.TrialUntil.Format(time.RFC3339Nano)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO suite_bindings VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(workspace_id, store_id, brand_id, team_id, capability) DO UPDATE SET revision = excluded.revision,
		formal_installation = excluded.formal_installation, trial_installation = excluded.trial_installation, trial_until = excluded.trial_until`,
		caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, next.Capability, next.Revision,
		next.FormalInstallation, next.TrialInstallation, deadline); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO suite_binding_receipts VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ReceiptID, caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, next.Capability, next.Revision,
		r.Action, next.FormalInstallation, next.TrialInstallation, deadline, r.CreatedAt.Format(time.RFC3339Nano))
	return err
}

func resolveSuiteBinding(ctx context.Context, q queryRower, caller Caller, req SuiteResolveRequest) (string, string, int, error) {
	if req.Pin != nil {
		admissions, err := queryCount(ctx, q, `SELECT COUNT(*) FROM suite_binding_receipts
			WHERE workspace_id = ? AND store_id = ? AND brand_id = ? AND team_id IN ('', ?) AND capability = ?
			  AND (formal_installation = ? OR trial_installation = ?)`,
			caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, req.Capability,
			req.Pin.InstallationID, req.Pin.InstallationID)
		if err != nil {
			return "", "", 0, err
		}
		if req.Pin.InstallationID == "" || admissions == 0 {
			return "", "", 0, ErrForbidden
		}
		return req.Pin.InstallationID, "pinned", 0, nil
	}
	var configured bool
	for _, team := range []string{caller.TeamID, ""} {
		caller.TeamID = team
		state, err := getSuiteBinding(ctx, q, caller, req.Capability)
		if err != nil {
			return "", "", 0, err
		}
		configured = configured || state.Revision != 0
		if state.TrialInstallation != "" && time.Now().Before(state.TrialUntil) {
			return state.TrialInstallation, "trial", state.Revision, nil
		}
		if state.FormalInstallation != "" {
			return state.FormalInstallation, "formal", state.Revision, nil
		}
		if team == "" {
			break
		}
	}
	if configured {
		return "", "", 0, ErrNotFound
	}
	return "", "", 0, ErrSuiteUnbound
}

// GetSuiteBindingReceipt returns the exact state committed by a scoped management operation.
func (s *Service) GetSuiteBindingReceipt(ctx context.Context, caller Caller, id string) (*SuiteBindingReceipt, error) {
	if err := requireSuiteAdmin(caller); err != nil {
		return nil, err
	}
	return getSuiteBindingReceipt(ctx, s.db, caller, id)
}

func getSuiteBindingReceipt(ctx context.Context, q queryRower, caller Caller, id string) (*SuiteBindingReceipt, error) {
	receipt := SuiteBindingReceipt{ReceiptID: id}
	var deadline, created string
	err := q.QueryRowContext(ctx, `SELECT capability, revision, action, formal_installation, trial_installation, trial_until, created_at
		FROM suite_binding_receipts WHERE receipt_id = ? AND workspace_id = ? AND store_id = ? AND brand_id = ? AND team_id = ?`,
		id, caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID).
		Scan(&receipt.State.Capability, &receipt.State.Revision, &receipt.Action, &receipt.State.FormalInstallation,
			&receipt.State.TrialInstallation, &deadline, &created)
	if err != nil {
		return nil, mapNoRows(err)
	}
	if deadline != "" {
		receipt.State.TrialUntil, err = time.Parse(time.RFC3339Nano, deadline)
		if err != nil {
			return nil, err
		}
	}
	receipt.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return nil, err
	}
	return &receipt, nil
}
