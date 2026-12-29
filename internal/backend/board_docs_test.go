package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"teda/internal/uiprotocol"
)

func TestBuiltinSuitesMatchCatalog(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "draft", "suites", "catalog.json"))
	if err != nil {
		t.Fatalf("read catalog.json: %v", err)
	}
	var cat struct {
		Suites []struct {
			PublisherID  string   `json:"publisher_id"`
			SuiteID      string   `json:"suite_id"`
			Revision     int      `json:"revision"`
			ArtifactType string   `json:"artifact_type"`
			Effects      []string `json:"effects"`
		} `json:"suites"`
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatalf("unmarshal catalog.json: %v", err)
	}

	wsDir := t.TempDir()
	stateDir := t.TempDir()
	_, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	out, err := cli.BoardGet(context.Background(), uiprotocol.BoardGetArgs{})
	if err != nil {
		t.Fatalf("BoardGet: %v", err)
	}
	if out.Docs != nil {
		t.Fatalf("plain BoardGet should not populate Docs, got %+v", out.Docs)
	}
	if len(out.Suites) != len(cat.Suites) {
		t.Fatalf("suites count = %d, want %d", len(out.Suites), len(cat.Suites))
	}

	byID := make(map[string]uiprotocol.BoardSuiteInfo, len(out.Suites))
	for _, s := range out.Suites {
		byID[s.SuiteID] = s
	}
	for _, want := range cat.Suites {
		fullID := want.PublisherID + "/" + want.SuiteID
		got, ok := byID[fullID]
		if !ok {
			t.Fatalf("missing suite %s in board output", fullID)
		}
		if got.SuiteRevision != strconv.Itoa(want.Revision) {
			t.Fatalf("suite %s revision = %q, want %d", fullID, got.SuiteRevision, want.Revision)
		}
		if got.ArtifactType != want.ArtifactType {
			t.Fatalf("suite %s artifact_type = %q, want %q", fullID, got.ArtifactType, want.ArtifactType)
		}
		if !slices.Equal(got.Effects, want.Effects) {
			t.Fatalf("suite %s effects = %v, want %v", fullID, got.Effects, want.Effects)
		}
	}
}
