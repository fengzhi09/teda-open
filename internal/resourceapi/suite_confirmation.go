package resourceapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"time"

	"teda/internal/resource"
)

const suiteConfirmationTTL = 5 * time.Minute

func (d *Dispatcher) issueSuiteConfirmation(b Binding, plan resource.SuiteChangePlan) (string, error) {
	if len(plan.Reasons) == 0 || (plan.Target != nil && plan.Target.Terms.Status == resource.SuiteTermsAbsent) {
		return "", nil
	}
	var expires [8]byte
	binary.BigEndian.PutUint64(expires[:], uint64(d.suiteNow().Add(suiteConfirmationTTL).Unix()))
	signature, err := d.suiteConfirmationMAC(b, plan, expires[:])
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(append(expires[:], signature...)), nil
}

func (d *Dispatcher) checkSuiteConfirmation(b Binding, token string) resource.SuiteChangeReview {
	return func(plan resource.SuiteChangePlan) error {
		if len(token) != base64.RawURLEncoding.EncodedLen(8+sha256.Size) {
			return resource.ErrConfirmationRequired
		}
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(raw) != 8+sha256.Size {
			return resource.ErrConfirmationRequired
		}
		exp := time.Unix(int64(binary.BigEndian.Uint64(raw[:8])), 0)
		if !d.suiteNow().Before(exp) {
			return resource.ErrConfirmationRequired
		}
		signature, err := d.suiteConfirmationMAC(b, plan, raw[:8])
		if err != nil {
			return err
		}
		if !hmac.Equal(raw[8:], signature) {
			return resource.ErrConfirmationRequired
		}
		return nil
	}
}

func (d *Dispatcher) suiteConfirmationMAC(binding Binding, plan resource.SuiteChangePlan, expires []byte) ([]byte, error) {
	payload, err := json.Marshal(struct {
		Subject string
		GoalID  string
		Plan    resource.SuiteChangePlan
	}{binding.SubjectID, binding.GoalID, plan})
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, d.suiteConfirmationKey[:])
	mac.Write(expires)
	mac.Write(payload)
	return mac.Sum(nil), nil
}
