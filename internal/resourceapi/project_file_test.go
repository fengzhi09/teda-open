//go:build unix

package resourceapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestProjectFileGatewayRealBinary(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(dir, "A")
	b := filepath.Join(dir, "B")
	for _, path := range []string{a, b, filepath.Join(a, "copies"), filepath.Join(b, "docs")} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	want := []byte(genToken(t))
	src := filepath.Join(b, "docs", "sample.txt")
	destination := filepath.Join(a, "copies", "sample.txt")
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(a, "sample.txt"), []byte("A has a different file"))
	write(src, want)
	scope := ProjectFileScope{WorkspaceID: "A", SubjectID: "operator", GoalID: "g-A", TaskID: "t-A", GoalRevision: 3}
	grant := ProjectFileGrant{
		ID: "B-file", Purpose: "fixture import", Scope: scope, Source: ProjectFileLocation{WorkspaceID: "B", Root: b, Path: "docs/sample.txt"},
		Revision: "B-v1", SHA256: projectFileDigest(want), ReadGeneration: "read-1", ExpiresAt: time.Now().Add(time.Hour).UTC(),
	}
	policy := filepath.Join(dir, "file-policy.json")
	writeJSON := func(path string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		write(path, data)
	}
	setGrants := func(grants ...ProjectFileGrant) {
		t.Helper()
		newPolicy := policy + ".new"
		writeJSON(newPolicy, append([]ProjectFileGrant{}, grants...))
		if err := os.Rename(newPolicy, policy); err != nil {
			t.Fatal(err)
		}
	}
	setGrants()
	tokenA, tokenOther := genToken(t), genToken(t)
	binding := Binding{SubjectID: scope.SubjectID, GoalID: scope.GoalID, TaskID: scope.TaskID, GoalRevision: scope.GoalRevision}
	binding.Caller.Role = "reader"
	binding.Caller.WorkspaceID = scope.WorkspaceID
	otherBinding := binding
	otherBinding.TaskID = "t-other"
	tokens := filepath.Join(dir, "tokens.json")
	writeJSON(tokens, []map[string]any{
		{"token_sha256": projectFileDigest([]byte(tokenA)), "binding": binding},
		{"token_sha256": projectFileDigest([]byte(tokenOther)), "binding": otherBinding},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	state := filepath.Join(dir, "records")
	serve := func() Readiness {
		t.Helper()
		cmd := exec.CommandContext(ctx, buildMCPBinary(t), "serve", "--root", filepath.Join(dir, "resources"),
			"--listen", "127.0.0.1:0", "--tokens-file", tokens, "--project-file-policy", policy, "--project-file-state", state,
			"--workspace", scope.WorkspaceID, "--project-file-workspace-root", a)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		line, err := bufio.NewReader(stdout).ReadBytes('\n')
		var ready Readiness
		if err != nil || json.Unmarshal(line, &ready) != nil {
			t.Fatalf("项目文件网关未启动：%s %v", line, err)
		}
		return ready
	}
	ready := serve()
	client := connectStreamableClient(t, ctx, ready.MCPURL, tokenA, false)
	other := connectStreamableClient(t, ctx, ready.MCPURL, tokenOther, false)
	call := func(session *mcp.ClientSession, name string, in any, fail bool) *mcp.CallToolResult {
		t.Helper()
		out, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: in})
		if err != nil || out.IsError != fail {
			t.Fatalf("%s expected failure=%v: %+v, %v", name, fail, out, err)
		}
		return out
	}
	hasNoDestination := func() {
		t.Helper()
		if _, err := os.Stat(destination); !os.IsNotExist(err) {
			t.Fatalf("unexpected destination: %v", err)
		}
	}
	inspect := ProjectFileInput{GrantID: grant.ID}
	read := ProjectFileReadInput{
		GrantID: grant.ID, ExpectedSHA256: grant.SHA256, ExpectedReadGeneration: grant.ReadGeneration,
	}
	copyInput := ProjectFileTransferInput{
		GrantID: grant.ID, OperationID: "once", ExpectedSHA256: grant.SHA256,
		ExpectedReadGeneration: grant.ReadGeneration, ExpectedWriteGeneration: "write-1",
	}
	lookup := ProjectFileCopyInput{GrantID: grant.ID, OperationID: copyInput.OperationID}
	call(client, ToolProjectFileRead, read, true)
	setGrants(grant)
	info := decodeToolText[ProjectFileInfo](t, call(client, ToolProjectFileInspect, inspect, false))
	if info.CanCopy || info.SourceWorkspaceID != "B" || info.SHA256 != grant.SHA256 || info.Revision != "B-v1" {
		t.Fatalf("unexpected file scope: %+v", info)
	}
	file := decodeToolText[ProjectFileReadOutput](t, call(client, ToolProjectFileRead, read, false))
	if file.Content != base64.StdEncoding.EncodeToString(want) {
		t.Fatalf("got the wrong project's file: %q", file.Content)
	}
	call(other, ToolProjectFileRead, read, true)
	call(client, ToolProjectFileCopy, copyInput, true)
	hasNoDestination()

	grant.Write = &ProjectFileWriteGrant{
		Destination: ProjectFileLocation{WorkspaceID: "A", Root: a, Path: "copies/sample.txt"},
		Generation:  "write-1", ExpiresAt: grant.ExpiresAt,
	}
	foreign := t.TempDir()
	foreign, err = filepath.EvalSymlinks(foreign)
	if err != nil {
		t.Fatal(err)
	}
	wrongTarget := grant
	writeGrant := *grant.Write
	writeGrant.Destination.Root, writeGrant.Destination.Path = foreign, "forbidden.txt"
	wrongTarget.Write = &writeGrant
	setGrants(wrongTarget)
	call(client, ToolProjectFileCopy, copyInput, true)
	if _, err := os.Stat(filepath.Join(foreign, "forbidden.txt")); !os.IsNotExist(err) {
		t.Fatalf("independent gateway wrote outside the registered workspace: %v", err)
	}
	setGrants(grant)
	call(client, ToolProjectFileInspect, inspect, false)
	hasNoDestination()
	stale := copyInput
	stale.ExpectedWriteGeneration = "write-old"
	call(client, ToolProjectFileCopy, stale, true)
	write(src, []byte("replaced in B"))
	call(client, ToolProjectFileCopy, copyInput, true)
	hasNoDestination()
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(a, "sample.txt"), src); err != nil {
		t.Fatal(err)
	}
	call(client, ToolProjectFileRead, read, true)
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	write(src, want)
	if err := os.Remove(filepath.Join(a, "copies")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b, "docs"), filepath.Join(a, "copies")); err != nil {
		t.Fatal(err)
	}
	call(client, ToolProjectFileCopy, copyInput, true)
	if err := os.Remove(filepath.Join(a, "copies")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(a, "copies"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(destination, []byte("already present"))
	call(client, ToolProjectFileCopy, copyInput, true)
	if got, err := os.ReadFile(destination); err != nil || string(got) != "already present" {
		t.Fatalf("existing file overwritten: %q %v", got, err)
	}
	if err := os.Remove(destination); err != nil {
		t.Fatal(err)
	}
	makePending := func(operation, stageName, phase string) {
		t.Helper()
		lookup := ProjectFileCopyInput{GrantID: grant.ID, OperationID: operation}
		key, err := projectFileOperationKey(binding, lookup)
		if err != nil {
			t.Fatal(err)
		}
		stageDir := filepath.Join(a, "copies", stageName)
		if err := os.Mkdir(stageDir, 0o700); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(stageDir, "data"), want)
		writeJSON(filepath.Join(state, key+".json"), projectFileRecord{
			Scope: scope, GrantDigest: projectFileHash(grant), Stage: stageName + "/data", LinkPhase: phase,
			Receipt: ProjectFileReceipt{File: grant.info(), OperationID: operation,
				Action: "copy", Status: "pending", Bytes: len(want), DestinationBefore: "absent"},
		})
	}
	unknown := copyInput
	unknown.OperationID = "ambiguous-link"
	makePending(unknown.OperationID, ".teda-copy-unknown", "")
	call(client, ToolProjectFileCopy, unknown, true)
	hasNoDestination()
	makePending(copyInput.OperationID, ".teda-copy-prepared", projectFileLinkPrepared)
	result := decodeToolText[ProjectFileReceipt](t, call(client, ToolProjectFileCopy, copyInput, false))
	if _, err := os.Lstat(filepath.Join(a, "copies", ".teda-copy-prepared")); !os.IsNotExist(err) {
		t.Fatalf("prepared stage remained after retry: %v", err)
	}
	if result.Status != "copied" || result.Writes != 1 || result.DestinationBefore != "absent" || result.DestinationAfter != grant.SHA256 {
		t.Fatalf("unexpected receipt: %+v", result)
	}
	if got, err := os.ReadFile(destination); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("unexpected destination: %q %v", got, err)
	}
	// Recreate the precise journal/filesystem state left after linking but before
	// the final receipt, then verify recovery only records the existing link.
	pendingInput := copyInput
	pendingInput.OperationID = "link-before-receipt"
	pendingLookup := ProjectFileCopyInput{GrantID: grant.ID, OperationID: pendingInput.OperationID}
	key, err := projectFileOperationKey(binding, pendingLookup)
	if err != nil {
		t.Fatal(err)
	}
	stageName := ".teda-copy-fixture"
	stageDir := filepath.Join(a, "copies", stageName)
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(destination, filepath.Join(stageDir, "data")); err != nil {
		t.Fatal(err)
	}
	pending := result
	pending.Status, pending.OperationID, pending.Writes, pending.DestinationAfter = "pending", pendingInput.OperationID, 0, ""
	writeJSON(filepath.Join(state, key+".json"), projectFileRecord{
		Scope: scope, Receipt: pending, GrantDigest: projectFileHash(grant), Stage: stageName + "/data",
	})
	observed := decodeToolText[ProjectFileReceipt](t, call(client, ToolProjectFileReceipt, pendingLookup, false))
	if observed.Status != "pending" || observed.Writes != 0 {
		t.Fatalf("side-effecting receipt lookup: %+v", observed)
	}
	recovered := decodeToolText[ProjectFileReceipt](t, call(client, ToolProjectFileCopy, pendingInput, false))
	if recovered.Status != "copied" || recovered.Writes != 1 || recovered.DestinationAfter != grant.SHA256 {
		t.Fatalf("pending copy recovery failed: %+v", recovered)
	}
	write(src, []byte("B advanced after the copy"))
	write(destination, []byte("A edited after the copy"))
	freshServer := serve()
	fresh := connectStreamableClient(t, ctx, freshServer.MCPURL, tokenA, false)
	replay := decodeToolText[ProjectFileReceipt](t, call(fresh, ToolProjectFileCopy, copyInput, false))
	if replay != result {
		t.Fatalf("different original receipt after restart: %+v != %+v", replay, result)
	}
	if got, err := os.ReadFile(destination); err != nil || string(got) != "A edited after the copy" {
		t.Fatalf("replay wrote the file: %q %v", got, err)
	}
	call(other, ToolProjectFileReceipt, lookup, true)
	resp := doProjectFileHTTP(t, ready.HTTPURL, tokenA, FuncProjectFileReceipt, lookup)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("receipt through host route: %s", resp.Status)
	}
	resp.Body.Close()
	setGrants()
	call(client, ToolProjectFileReceipt, lookup, true)
	call(client, ToolProjectFileCopy, copyInput, true)
	rotated := grant
	rotated.ReadGeneration = "read-2"
	setGrants(rotated)
	call(client, ToolProjectFileReceipt, lookup, true)
	call(client, ToolProjectFileRead, read, true)
	expired := grant
	expired.ExpiresAt = time.Now().Add(-time.Minute).UTC()
	setGrants(expired)
	call(client, ToolProjectFileRead, read, true)

	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			data, err := os.ReadFile(filepath.Join(state, entry.Name()))
			if err != nil || bytes.Contains(data, want) {
				t.Fatalf("raw file content leaked into audit: %v", err)
			}
		}
	}
}

func doProjectFileHTTP(t *testing.T, url, token, function string, input any) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{"func_name": function, "func_args": input})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
