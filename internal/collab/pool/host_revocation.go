package pool

import "time"

// RevokeHost is a trusted host-side management operation. It stops one
// physical host in one collaboration space from taking new work across every
// project binding it has in that space. Deployments must not expose it to
// ordinary runtime callers, and the target host id must come from paired
// bindings rather than caller-supplied identity. Other physical hosts, other
// spaces, role definitions and existing lease records are left untouched.
//
// Revocation is persisted in host state. Repeating it with the same arguments
// succeeds; an unknown binding fails. Revocation survives JSON restore and
// authorization refresh, rejects re-registration of the old binding, and
// blocks heartbeats, lease acquisition or replay, target selection, instance
// registration and pre-execution validation with ErrHostRevoked. Existing
// leases stay as reconciliation input but cannot be revived or used for new
// actions.
func (s *State) RevokeHost(now time.Time, space SpaceID, host HostID) error {
	if err := s.ready(); err != nil {
		return err
	}
	if !validText(string(space)) || !validText(string(host)) {
		return ErrInvalidIdentity
	}
	found := false
	for _, h := range s.Hosts {
		if h == nil || h.SpaceID != space || h.HostID != host {
			continue
		}
		found = true
		h.Revoked = true
		h.HeartbeatExpiresAt = time.Time{}
		h.LastHeartbeatGen = 0
	}
	if !found {
		return ErrHostNotRegistered
	}
	for _, inst := range s.Instances {
		if inst == nil || inst.SpaceID != space || inst.HostID != host {
			continue
		}
		inst.HeartbeatExpiresAt = time.Time{}
		inst.LastHeartbeatGen = 0
	}
	return nil
}
