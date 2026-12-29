package backend

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/knowledge"
	"teda/internal/resource"
	"teda/internal/resourceapi"
	"teda/internal/uiprotocol"
)

func TestManagerMCPCatalogMatchesToolsList(t *testing.T) {
	ctx := t.Context()
	services, err := managerMCPCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 注册实际工具处理器，通过内存传输以合成的普通身份读取 tools/list。
	dispatcher, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources:   new(resource.Service),
		AskObserver: func(resourceapi.AskInitiation) { t.Error("tools/list triggered a consultation") },
		ResolveAskRoute: func(context.Context, resourceapi.Binding, string, string) (resourceapi.AskDispatch, error) {
			t.Error("tools/list attempted to resolve a consultation")
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := resourceapi.NewFixedAuthorizer(resourceapi.Binding{
		SubjectID: "catalog-fixture-reader",
		Caller:    resource.Caller{Role: resource.RoleReader, WorkspaceID: "catalog-fixture-workspace"},
	}, "")
	resourceServer, err := dispatcher.StdioServer(reader)
	if err != nil {
		t.Fatal(err)
	}
	var knowledgeService knowledge.Service
	knowledgeServer, err := knowledgeService.MCPServer(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	byName := make(map[string]uiprotocol.MCPTool)
	for _, service := range services {
		for _, tool := range service.Tools {
			byName[tool.Name] = tool
		}
	}
	for _, server := range []*mcp.Server{resourceServer, knowledgeServer} {
		for _, actual := range listCatalogFixtureTools(t, server) {
			got, ok := byName[actual.Name]
			if !ok {
				t.Errorf("tools/list lists %s, but the catalog does not", actual.Name)
				continue
			}
			if got.Description != actual.Description || got.Title != actual.Title {
				t.Errorf("%s title or description differs from tools/list", actual.Name)
			}
			assertCatalogSchema(t, actual.Name, "input", got.InputSchema, actual.InputSchema)
			assertCatalogSchema(t, actual.Name, "output", got.OutputSchema, actual.OutputSchema)
		}
	}
}

func assertCatalogSchema(t *testing.T, tool, direction string, got json.RawMessage, want any) {
	t.Helper()
	var schema any
	if len(got) != 0 {
		if err := json.Unmarshal(got, &schema); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(schema, want) {
		t.Errorf("%s %s schema differs from tools/list: got %s, want %v", tool, direction, got, want)
	}
}

func listCatalogFixtureTools(t *testing.T, server *mcp.Server) []*mcp.Tool {
	t.Helper()
	ctx := t.Context()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog-test", Version: "0.1.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	var listed []*mcp.Tool
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		listed = append(listed, tool)
	}
	return listed
}
