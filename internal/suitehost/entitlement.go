package suitehost

import (
	"context"
	"errors"
	"os"
	"strings"

	"teda/internal/resource"
	"teda/internal/suitebilling"
)

// EntitlementCheck reads the configured ledger when a protected release is used.
func EntitlementCheck() resource.SuiteEntitlementCheck {
	dir := strings.TrimSpace(os.Getenv(suitebilling.HostDirEnv))
	if dir == "" {
		return nil
	}
	return func(ctx context.Context, caller resource.Caller, key resource.SuiteKey) error {
		store, err := suitebilling.OpenHost(ctx, dir, true)
		if errors.Is(err, os.ErrNotExist) {
			return resource.ErrForbidden
		}
		if err != nil {
			return err
		}
		defer store.Close()
		err = store.CheckEntitlement(ctx, caller, key)
		if errors.Is(err, suitebilling.ErrDenied) {
			return resource.ErrForbidden
		}
		return err
	}
}
