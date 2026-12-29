//go:build !linux && !darwin

package feedback

import (
	"context"
	"os"
)

// Feedback host configuration requires verifiable owner-only directory permissions.
func ownedByHost(os.FileInfo) bool    { return false }
func trustedOwner(os.FileInfo) bool   { return false }
func exclusiveOwner(os.FileInfo) bool { return false }

func observeGrants(context.Context, string, os.FileInfo, []hostRegistration) (map[string]bool, error) {
	return nil, ErrDenied
}

func feedbackFileIdentity(os.FileInfo) string { return "" }

func viewGrants(context.Context, string, os.FileInfo, []hostRegistration) (map[string]bool, error) {
	return nil, ErrInvalid
}
