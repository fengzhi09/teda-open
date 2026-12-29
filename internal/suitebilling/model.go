package suitebilling

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"teda/internal/resource"
)

var (
	ErrInvalid  = errors.New("invalid suite billing input")
	ErrConflict = errors.New("suite billing record conflict")
	ErrDenied   = errors.New("suite billing authorization denied")
	ErrQuota    = errors.New("suite call quota exhausted")
	ErrNotFound = errors.New("suite billing record not found")
)

// QuotaError describes the calls that occupy the current holding's allowance.
type QuotaError struct {
	Limit      int64
	Successful int64
	Reserved   int64
	Unknown    int64
}

func (e *QuotaError) Error() string {
	return fmt.Sprintf("%s: limit %d, successful %d, reserved %d, pending reconciliation %d",
		ErrQuota, e.Limit, e.Successful, e.Reserved, e.Unknown)
}

func (e *QuotaError) Unwrap() error { return ErrQuota }

// FeatureGrant opens one feature under a confirmed workspace authorization.
type FeatureGrant struct {
	Workspace     string    `json:"workspace"`
	Feature       string    `json:"feature"`
	Authorization string    `json:"authorization"`
	PriceRevision string    `json:"price_revision"`
	Currency      string    `json:"currency"`
	Minor         int64     `json:"minor"`
	ExpiresAt     time.Time `json:"expires_at,omitzero"`
}

// Holding is the workspace's right to use one publisher's suite.
// CallLimit bounds successful and outstanding calls over the lifetime of the workspace holding.
type Holding struct {
	Workspace     string            `json:"workspace"`
	Suite         resource.SuiteKey `json:"suite"`
	Feature       string            `json:"feature"`
	Authorization string            `json:"authorization"`
	Price         Price             `json:"price"`
	CallLimit     int64             `json:"call_limit"`
	ExpiresAt     time.Time         `json:"expires_at,omitzero"`
}

// Price uses integer minor units and an immutable revision.
type Price struct {
	Revision     string `json:"revision"`
	Currency     string `json:"currency"`
	HoldingMinor int64  `json:"holding_minor"`
	CallMinor    int64  `json:"call_minor"`
}

// Request pins the inputs the trusted host authorized for a business call.
type Request struct {
	Workspace     string                   `json:"workspace"`
	InvocationID  string                   `json:"invocation_id"`
	Selection     resource.SuiteTarget     `json:"selection,omitzero"`
	Target        resource.SuiteVersionRef `json:"target"`
	Authorization string                   `json:"authorization"`
	PriceRevision string                   `json:"price_revision"`
	InputDigest   string                   `json:"input_digest"`
}

type Status string

const (
	Reserved  Status = "reserved"
	Unknown   Status = "unknown"
	Succeeded Status = "succeeded"
	Failed    Status = "failed"
	Canceled  Status = "canceled"
)

// Receipt keeps the original terms even after the workspace updates its holding.
type Receipt struct {
	ID           string    `json:"id"`
	Request      Request   `json:"request"`
	Price        Price     `json:"price"`
	Feature      string    `json:"feature,omitempty"`
	FeatureGrant string    `json:"feature_grant"`
	HoldingGrant string    `json:"holding_grant"`
	Status       Status    `json:"status"`
	Evidence     string    `json:"evidence,omitempty"`
	AdmittedAt   time.Time `json:"admitted_at"`
}

// Outcome is supplied only by the trusted host after checking a run or reconciling its effect.
type Outcome struct {
	Request   Request
	ReceiptID string
	Status    Status
	Evidence  string
}

// Line records the evidence and amount behind an entry in the local preview.
type Line struct {
	At                     time.Time         `json:"at"`
	Kind                   string            `json:"kind"`
	Suite                  resource.SuiteKey `json:"suite"`
	Subject                string            `json:"subject"`
	Feature                string            `json:"feature,omitempty"`
	Reference              string            `json:"reference"`
	PriceRevision          string            `json:"price_revision,omitempty"`
	Currency               string            `json:"currency,omitempty"`
	Minor                  int64             `json:"minor"`
	AuthorizationContinued bool              `json:"authorization_continued,omitempty"`
	AuthorizationRestarted bool              `json:"authorization_restarted,omitempty"`
	Adjustment             *Adjustment       `json:"adjustment,omitempty"`
}

type Preview struct {
	Workspace      string         `json:"workspace"`
	ActiveFeatures int            `json:"active_features"`
	HeldSuites     int            `json:"held_suites"`
	Successful     int            `json:"successful_calls"`
	Reserved       int            `json:"reserved_calls"`
	Unknown        int            `json:"unknown_calls"`
	LocalPreview   bool           `json:"local_preview"`
	Features       []FeatureGrant `json:"features"`
	Holdings       []Holding      `json:"holdings"`
	Lines          []Line         `json:"lines"`
	Calls          []Receipt      `json:"calls"`
}

func Digest(input []byte) string {
	digest := sha256.Sum256(input)
	return hex.EncodeToString(digest[:])
}

func (r Request) valid() bool {
	digest, err := hex.DecodeString(r.InputDigest)
	return err == nil && len(digest) == sha256.Size && strings.ToLower(r.InputDigest) == r.InputDigest &&
		(r.Selection.Pin.InstallationID == "" || (r.Selection.Pin.Version == r.Target && r.Selection.Scope.WorkspaceID == r.Workspace)) &&
		r.Target.Revision > 0 && validSuite(r.Target.SuiteKey) &&
		validText(r.Workspace, r.InvocationID, r.Target.Entry, r.Authorization, r.PriceRevision)
}

func validSuite(suite resource.SuiteKey) bool {
	return validText(suite.PublisherID, suite.SuiteID)
}

func validText(values ...string) bool {
	for _, value := range values {
		if value == "" || len(value) > 512 || value != strings.TrimSpace(value) || strings.ContainsAny(value, "\x00\r\n") {
			return false
		}
	}
	return true
}

func validCurrency(value string) bool {
	return len(value) == 3 && strings.Trim(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
}

func active(expiresAt, now time.Time) bool {
	return expiresAt.IsZero() || now.Before(expiresAt)
}
