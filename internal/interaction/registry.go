package interaction

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
)

type driverEntry struct {
	driver  Driver
	desc    DriverDescriptor
	enabled bool
}

type driverRegistry struct {
	mu      sync.RWMutex
	drivers map[string]*driverEntry
}

func newDriverRegistry() *driverRegistry {
	return &driverRegistry{
		drivers: make(map[string]*driverEntry),
	}
}

func normalizeDescriptor(d DriverDescriptor) (DriverDescriptor, error) {
	if err := validateRequiredID(d.ID, "driver.id"); err != nil {
		return DriverDescriptor{}, err
	}
	if !d.Kind.Known() {
		return DriverDescriptor{}, fmt.Errorf("%w: 未知驱动类型 %q", ErrInvalidInput, d.Kind)
	}
	if strings.TrimSpace(d.Version) == "" {
		return DriverDescriptor{}, fmt.Errorf("%w: driver.version 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(d.InstanceID) == "" {
		return DriverDescriptor{}, fmt.Errorf("%w: driver.instance_id 不能为空", ErrInvalidInput)
	}
	if len(d.Actions) == 0 {
		return DriverDescriptor{}, fmt.Errorf("%w: driver.actions 不能为空", ErrInvalidInput)
	}
	actionSeen := make(map[ActionKind]struct{}, len(d.Actions))
	actions := make([]ActionKind, 0, len(d.Actions))
	for _, a := range d.Actions {
		if !a.Known() {
			return DriverDescriptor{}, fmt.Errorf("%w: 驱动声明了未知动作 %q", ErrInvalidInput, a)
		}
		if _, dup := actionSeen[a]; dup {
			continue
		}
		actionSeen[a] = struct{}{}
		actions = append(actions, a)
	}
	slices.Sort(actions)

	scopes, err := normalizeScopes(d.Scopes)
	if err != nil {
		return DriverDescriptor{}, err
	}
	return DriverDescriptor{
		ID:         strings.TrimSpace(d.ID),
		Kind:       d.Kind,
		Version:    strings.TrimSpace(d.Version),
		InstanceID: strings.TrimSpace(d.InstanceID),
		Title:      SanitizeSummary(d.Title),
		Summary:    SanitizeSummary(d.Summary),
		Actions:    actions,
		Scopes:     scopes,
	}, nil
}

func cloneDescriptor(d DriverDescriptor) DriverDescriptor {
	cp := d
	cp.Actions = slices.Clone(d.Actions)
	cp.Scopes = slices.Clone(d.Scopes)
	return cp
}

func (r *driverRegistry) register(drv Driver) error {
	if drv == nil {
		return fmt.Errorf("%w: 驱动实例不能为空", ErrInvalidInput)
	}
	desc, err := normalizeDescriptor(drv.Descriptor())
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers[desc.ID] = &driverEntry{
		driver:  drv,
		desc:    desc,
		enabled: true,
	}
	return nil
}

func (r *driverRegistry) unregister(driverID string) error {
	if err := validateRequiredID(driverID, "driver_id"); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.drivers[driverID]; !ok {
		return fmt.Errorf("%w: 驱动 %q 未登记", ErrDriverUnavailable, driverID)
	}
	delete(r.drivers, driverID)
	return nil
}

func (r *driverRegistry) setEnabled(driverID string, enabled bool) error {
	if err := validateRequiredID(driverID, "driver_id"); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.drivers[driverID]
	if !ok {
		return fmt.Errorf("%w: 驱动 %q 未登记", ErrDriverUnavailable, driverID)
	}
	entry.enabled = enabled
	return nil
}

func (r *driverRegistry) list() []DriverStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]DriverStatus, 0, len(r.drivers))
	for _, entry := range r.drivers {
		out = append(out, DriverStatus{
			Descriptor: cloneDescriptor(entry.desc),
			Enabled:    entry.enabled,
			Available:  entry.enabled && entry.driver != nil,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Descriptor.ID < out[j].Descriptor.ID
	})
	return out
}

func (r *driverRegistry) lookupUsable(
	driverID, expectedVersion, expectedInstanceID string,
	action ActionKind,
	requiredScope Scope,
) (Driver, DriverDescriptor, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.drivers[driverID]
	if !ok || entry.driver == nil {
		return nil, DriverDescriptor{}, fmt.Errorf("%w: 驱动 %q 未登记", ErrDriverUnavailable, driverID)
	}
	if !entry.enabled {
		return nil, DriverDescriptor{}, fmt.Errorf("%w: 驱动 %q 已停用", ErrDriverDisabled, driverID)
	}
	if expectedVersion != "" && entry.desc.Version != expectedVersion {
		return nil, DriverDescriptor{}, fmt.Errorf("%w: 期望版本 %q，当前版本 %q", ErrDriverMismatch, expectedVersion, entry.desc.Version)
	}
	if expectedInstanceID != "" && entry.desc.InstanceID != expectedInstanceID {
		return nil, DriverDescriptor{}, fmt.Errorf("%w: 期望实例 %q，当前实例 %q", ErrDriverMismatch, expectedInstanceID, entry.desc.InstanceID)
	}
	if action != "" && !slices.Contains(entry.desc.Actions, action) {
		return nil, DriverDescriptor{}, fmt.Errorf("%w: 驱动 %q 不支持动作 %q", ErrCapabilityUnsupported, driverID, action)
	}
	if requiredScope != "" && !slices.Contains(entry.desc.Scopes, requiredScope) {
		return nil, DriverDescriptor{}, fmt.Errorf("%w: 驱动 %q 不支持作用域 %q", ErrCapabilityUnsupported, driverID, requiredScope)
	}
	return entry.driver, cloneDescriptor(entry.desc), nil
}
