package backendlaunch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"teda/internal/l2config"
)

// A first registration changes the confirmed plan as soon as config.yaml is
// written. Calls in this process may still join that exact registration while
// its owner is connecting. The entry expires when the owner returns.
type prepareBatchKey struct {
	configPath string
	digest     string
}

type prepareBatch struct {
	label     string
	binary    string
	isolation [sha256.Size]byte
	done      chan struct{}
	// Written before closing done and read only after receiving from it.
	revision string
	instance string
}

var prepareBatches sync.Map // map[prepareBatchKey]*prepareBatch

func findPrepareBatch(key prepareBatchKey) *prepareBatch {
	batch, ok := prepareBatches.Load(key)
	if !ok {
		return nil
	}
	return batch.(*prepareBatch)
}

func newPrepareBatch(plan *PreparePlan, opts PrepareManagedOptions) *prepareBatch {
	return &prepareBatch{
		label: plan.Label, binary: opts.Binary, isolation: registrationFingerprint(plan.boxLiteRegistration),
		done: make(chan struct{}),
	}
}

func registrationFingerprint(reg *l2config.BoxLiteConfig) [sha256.Size]byte {
	// BoxLite's registration contains typed runtime and model data. The plan
	// digest covers the selected profile, while joining also requires the exact
	// isolation registration.
	raw, _ := json.Marshal(reg)
	return sha256.Sum256(raw)
}

func (batch *prepareBatch) complete(key prepareBatchKey, handle *ManagedHandle) {
	if handle != nil && handle.Prepared.RegisteredNow {
		batch.revision, batch.instance = handle.Prepared.Plan.ConfigRevision, handle.InstanceID
	}
	prepareBatches.Delete(key)
	close(batch.done)
}

func (batch *prepareBatch) join(ctx context.Context, paths ManagedPaths, opts PrepareManagedOptions) (*ManagedHandle, error) {
	plan, err := planPrepareManaged(ctx, opts, true, false)
	if err != nil {
		return nil, err
	}
	if plan.WorkspaceID != opts.Confirm.WorkspaceID || plan.Digest != opts.Confirm.PlanDigest ||
		plan.Label != batch.label || opts.Binary != batch.binary || registrationFingerprint(plan.boxLiteRegistration) != batch.isolation {
		return nil, prepareConfirmationChanged()
	}

	timer := time.NewTimer(durationOr(opts.LockTimeout, DefaultManagedLockTimeout))
	defer timer.Stop()
	select {
	case <-batch.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("其他调用正在准备受管后台，等待超时")
	}
	if batch.revision == "" || batch.instance == "" {
		return nil, prepareConfirmationChanged()
	}
	plan.ConfigRevision = batch.revision
	info, err := verifyPrepareRegistration(ctx, paths, plan, opts)
	if err != nil {
		return nil, err
	}

	handle, err := DiscoverManaged(ctx, managedPrepareConnectOptions(opts))
	if err != nil {
		return nil, err
	}
	if handle.InstanceID != batch.instance {
		_ = handle.Release()
		return nil, prepareConfirmationChanged()
	}
	return finishPreparedConnection(ctx, handle, info, nil)
}
