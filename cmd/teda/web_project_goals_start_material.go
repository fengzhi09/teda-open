package main

import (
	"context"
	"strconv"
	"strings"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type projectGoalsStartMaterialKey struct {
	client   *uiclient.ProjectWebClient
	scope    string
	revision int
	digest   string
}

type projectGoalsStartMaterialState uint8

const (
	projectGoalsStartWaiting projectGoalsStartMaterialState = iota
	projectGoalsStartPublished
	projectGoalsStartRevoked
)

type projectGoalsStartMaterial struct {
	key    projectGoalsStartMaterialKey
	state  projectGoalsStartMaterialState
	cancel context.CancelFunc
}

func (h *webProjectsHandler) trackProjectGoalsStartMaterial(p webProjectBinding, start *projectGoalsStartStream, cancel context.CancelFunc) func() {
	demand := start.args.Presales
	if demand == nil {
		return func() {}
	}
	revision, err := strconv.Atoi(strings.TrimSpace(demand.ExpectedSourceRevision))
	digest := strings.TrimSpace(demand.ExpectedSourceDigest)
	if err != nil || revision <= 0 || digest == "" {
		return func() {}
	}
	material := &projectGoalsStartMaterial{
		key:    projectGoalsStartMaterialKey{client: p.client, scope: string(p.cookieScope()), revision: revision, digest: digest},
		cancel: cancel,
	}
	start.material = material
	h.mu.Lock()
	if h.goalsStartMaterials == nil {
		h.goalsStartMaterials = make(map[*projectGoalsStartMaterial]struct{})
	}
	h.goalsStartMaterials[material] = struct{}{}
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.goalsStartMaterials, material)
	}
}

func (h *webProjectsHandler) stopRevokedProjectGoalsStarts(p webProjectBinding, argsJSON, resultJSON []byte) {
	var args uiprotocol.PresalesRevokeArgs
	var result uiprotocol.PresalesRevokeOut
	if uiprotocol.DecodeStrict(argsJSON, &args) != nil || uiprotocol.DecodeStrict(resultJSON, &result) != nil ||
		!args.Confirmed || !result.Revoked || result.Replayed || result.APIVersion != uiprotocol.APIVersion ||
		result.InstanceID != p.info.InstanceID || strings.TrimSpace(args.ExpectedBackendInstanceID) != p.info.InstanceID ||
		result.Workspace.WorkspaceID != p.info.WorkspaceID || strings.TrimSpace(args.ExpectedWorkspaceID) != p.info.WorkspaceID ||
		result.RequestID != args.RequestID || result.CommandID != strings.TrimSpace(args.CommandID) ||
		result.Subject != strings.TrimSpace(args.ExpectedSubject) || result.Store != strings.TrimSpace(args.Store) ||
		result.Team != strings.TrimSpace(args.Team) || result.RevokeStoreWide != args.RevokeStoreWide ||
		result.RevokedRevision != args.ExpectedRevision || result.SourceDigest != strings.TrimSpace(args.ExpectedSourceDigest) {
		return
	}
	key := projectGoalsStartMaterialKey{
		client: p.client, scope: string(p.cookieScope()), revision: result.RevokedRevision, digest: result.SourceDigest,
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for material := range h.goalsStartMaterials {
		if material.key != key {
			continue
		}
		if material.state == projectGoalsStartPublished {
			material.cancel()
		}
		// Before any opening, the backend can still send its normal JSON result.
		material.state = projectGoalsStartRevoked
	}
}
