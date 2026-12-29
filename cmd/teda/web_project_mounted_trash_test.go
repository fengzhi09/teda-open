package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"teda/internal/uiprotocol"
)

func TestMountedTrashRejectsProjectWithRequestInFlight(t *testing.T) {
	dir := t.TempDir()
	folder, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	const id = "p-flight"
	binding := webProjectBinding{root: dir, info: webProjectInfo{ID: id, Revision: 1}, gate: &sync.RWMutex{}}
	trash := &webMountedTrash{
		projects: map[string]webMountedProject{id: {binding: binding, folder: folder}},
		commands: make(map[string]webTrashCommand),
	}
	h := &webProjectsHandler{mounted: trash, projects: map[string]webProjectBinding{id: binding}}
	binding.gate.RLock()
	defer binding.gate.RUnlock()
	_, err = h.applyMountedTrash(context.Background(), webTrashRequest{
		Action: "delete_project", TargetID: id, ExpectedRevision: 1, CommandID: "in-flight-remove", Confirmed: true,
	})
	if !errors.Is(err, errTrashBusy) || trash.projects[id].binding.info.Revision != 1 ||
		trash.projects[id].deletedAt != nil || len(trash.commands) != 0 || h.projects[id].info.ID != id {
		t.Fatalf("removal changed a binding with an in-flight request: %v", err)
	}
	response := httptest.NewRecorder()
	writeWebTrashError(response, "test-instance", err)
	var payload uiprotocol.ErrorResponse
	if err := uiprotocol.DecodeStrict(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusConflict || payload.Error.Code != uiprotocol.CodeBusy || !payload.Error.Retryable {
		t.Fatalf("in-flight removal must allow retrying the same command: %d %s", response.Code, response.Body)
	}
}
