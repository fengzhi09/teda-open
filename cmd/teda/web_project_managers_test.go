package main

import (
	"encoding/json"
	"testing"

	"teda/internal/uiprotocol"
)

func webManagersArgs(project webProjectInfo, id string, view uiprotocol.ManagerView) uiprotocol.ManagersReadArgs {
	return uiprotocol.ManagersReadArgs{
		APIVersion: uiprotocol.APIVersion, RequestID: id, WorkspaceID: project.WorkspaceID,
		ExpectedBackendInstanceID: project.InstanceID, View: view,
	}
}

func webManagersRequest(t *testing.T, args uiprotocol.ManagersReadArgs) []byte {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(projectWebCall{FuncName: uiprotocol.FuncManagersRead, FuncArgs: raw})
	if err != nil {
		t.Fatal(err)
	}
	return body
}
