package resourceapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/datadisplay"
	"teda/internal/resource"
)

const catalogQuery = `{"version":1,"template":"table","source":"resource_catalog"}`

func TestDataDisplayMCPAuthorizationAndNegotiation(t *testing.T) {
	ctx := t.Context()
	token := genToken(t)
	workDir := t.TempDir()
	svc, err := resource.Open(resource.Config{RootDir: t.TempDir(), TrustedImportRoots: []string{workDir}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	dress, coding := filepath.Join(workDir, "dress"), filepath.Join(workDir, "coding")
	createSyntheticDressPackage(t, dress, 1, "SYNTHETIC-BODY-FORBIDDEN")
	createSyntheticCodingPackage(t, coding, 1, "SYNTHETIC-HIDDEN-PACKAGE")
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "display-workspace"}
	for _, fixture := range []struct{ dir, source, id string }{
		{dress, "apparel", "apparel.dress.recommend"},
		{coding, "coding", "coding.patch.guide"},
	} {
		if _, err := svc.ImportFromRoot(ctx, admin, resource.ImportRequest{Source: fixture.source, SrcDir: fixture.dir, Activate: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.GrantAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: admin.WorkspaceID, Source: fixture.source, PackageID: fixture.id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	fixed := NewFixedAuthorizer(Binding{
		SubjectID:       "tester",
		Caller:          resource.Caller{Role: resource.RoleReader, WorkspaceID: admin.WorkspaceID},
		AllowedPackages: []string{"apparel/apparel.dress.recommend"},
	}, token)
	d, err := NewDispatcher(Config{Resources: svc, Authorizer: fixed})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := d.Routes(DefaultRoutesOptions(nil))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	mcpURL := server.URL + "/mcp"
	catalog := datadisplay.CatalogID
	session := connectDisplayClient(t, mcpURL, token, ProtocolVersion, map[string]any{
		"rendererCapabilities": map[string]any{"1.0": map[string]any{"supportedCatalogIds": []string{catalog}}},
	})
	tools, err := session.ListTools(ctx, nil)
	if err != nil || !slices.ContainsFunc(tools.Tools, func(tool *mcp.Tool) bool { return tool.Name == datadisplay.QueryTool && tool.OutputSchema != nil }) {
		t.Fatalf("query schema missing: %v", err)
	}
	help, err := session.CallTool(ctx, &mcp.CallToolParams{Name: datadisplay.DescribeTool})
	if err != nil || help.IsError {
		t.Fatalf("describe failed: %v %#v", err, help)
	}
	helpText := help.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{"资源目录元数据", "精确值", "同一单位", "有序趋势", "0 是", "null 表示", `["蓝色",null]`} {
		if !strings.Contains(helpText, want) {
			t.Errorf("describe help missing %q", want)
		}
	}

	query := &mcp.CallToolParams{Name: datadisplay.QueryTool, Arguments: json.RawMessage(catalogQuery)}
	result, err := session.CallTool(ctx, query)
	if err != nil || result.IsError {
		t.Fatalf("query failed: %v %#v", err, result)
	}
	uri := datadisplay.URIPrefix + "table"
	link, _ := result.Meta[datadisplay.Extension].(map[string]any)
	if link["resourceUri"] != uri || link["mimeType"] != datadisplay.MIMEType || link["structuredContentSurfaceId"] != "teda-table" {
		t.Fatalf("invalid A2UI linkage: %#v", link)
	}
	catalogData, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	assertDisplayCatalogProjection(t, catalogData)

	resources, err := session.ListResources(ctx, nil)
	if err != nil || !slices.ContainsFunc(resources.Resources, func(resource *mcp.Resource) bool {
		return resource.URI == uri && resource.MIMEType == datadisplay.MIMEType
	}) {
		t.Fatalf("layout missing: %v", err)
	}
	layout, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil || len(layout.Contents) != 1 || layout.Contents[0].MIMEType != datadisplay.MIMEType ||
		!strings.Contains(layout.Contents[0].Text, `"component":"DataTable"`) || strings.Contains(layout.Contents[0].Text, "apparel") {
		t.Fatalf("invalid static layout: %v %#v", err, layout)
	}
	for _, result := range []mcp.CacheableResult{resources, layout} {
		if result.GetCacheScope() != "private" || result.GetTTLMs() != 0 {
			t.Errorf("invalid cache controls on %T: scope=%q ttl=%d", result, result.GetCacheScope(), result.GetTTLMs())
		}
	}
	for _, forbidden := range []string{uri + "?other=1", datadisplay.URIPrefix + "other"} {
		_, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: forbidden})
		var rpcErr *jsonrpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams {
			t.Errorf("expected invalid params for layout %s: %v", forbidden, err)
		}
	}
	for _, args := range []string{
		`{"version":1,"template":"table","source":"project_progress"}`,
		`{"version":1,"template":"table","source":"resource_catalog","workspace_id":"other"}`,
		`{"version":1,"template":"table","source":"resource_catalog","data":{}}`,
	} {
		invalid, err := session.CallTool(ctx, &mcp.CallToolParams{Name: datadisplay.QueryTool, Arguments: json.RawMessage(args)})
		if err != nil || extractToolProblem(t, invalid).Code != "InvalidQuery" {
			t.Fatalf("invalid query accepted: %v %#v", err, invalid)
		}
	}

	for _, settings := range []map[string]any{
		nil,
		{"rendererCapabilities": map[string]any{"1.0": map[string]any{"supportedCatalogIds": []string{"https://other.invalid"}}}},
	} {
		client := connectDisplayClient(t, mcpURL, token, ProtocolVersion, settings)
		fallback, err := client.CallTool(ctx, query)
		if err != nil || fallback.IsError || fallback.Meta[datadisplay.Extension] != nil || fallback.StructuredContent == nil || len(fallback.Content) != 1 {
			t.Fatalf("invalid fallback: %v %#v", err, fallback)
		}
	}
	generic := connectDisplayClient(t, mcpURL, token, ProtocolVersion, map[string]any{})
	negotiated, err := generic.CallTool(ctx, query)
	if err != nil || negotiated.IsError || negotiated.Meta[datadisplay.Extension] == nil {
		t.Fatalf("empty A2UI settings did not opt in: %v %#v", err, negotiated)
	}

	status, body, _ := httpFuncRoute(t, server.URL+"/api/func_routes", FuncDataDisplayQuery, json.RawMessage(catalogQuery), token)
	if status != http.StatusOK {
		t.Fatalf("func_routes returned %d: %s", status, body)
	}
	assertDisplayCatalogProjection(t, body)
	status, _, _ = httpFuncRoute(t, server.URL+"/api/func_routes", FuncDataDisplayQuery, json.RawMessage(catalogQuery), "")
	if status != http.StatusUnauthorized {
		t.Fatalf("anonymous func_routes returned %d", status)
	}

	native, err := d.NativeResourceHandler(ToolSearch, datadisplay.QueryTool, datadisplay.DescribeTool)
	if err != nil {
		t.Fatal(err)
	}
	nativeServer := httptest.NewServer(native)
	t.Cleanup(nativeServer.Close)
	restricted := connectDisplayClient(t, nativeServer.URL, token, NativeProtocolVersion, map[string]any{})
	restrictedTools, err := restricted.ListTools(ctx, nil)
	if err != nil || len(restrictedTools.Tools) != 1 || restrictedTools.Tools[0].Name != ToolSearch {
		t.Fatalf("native tools expanded: %v %#v", err, restrictedTools)
	}
	if ext := restricted.InitializeResult().Capabilities.Extensions; ext[datadisplay.Extension] != nil {
		t.Fatalf("native advertised A2UI: %#v", ext)
	}
	restrictedResources, err := restricted.ListResources(ctx, nil)
	if err != nil || slices.ContainsFunc(restrictedResources.Resources, func(item *mcp.Resource) bool {
		return strings.HasPrefix(item.URI, "a2ui:")
	}) {
		t.Fatalf("native resource list changed: %v %#v", err, restrictedResources)
	}
	if _, err := restricted.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri}); err == nil {
		t.Fatal("native direct layout read succeeded")
	}

	fixed.Revoke()
	if _, err := session.ListResources(ctx, nil); err == nil {
		t.Fatal("resource listing succeeded after revocation")
	}
	if _, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri}); err == nil {
		t.Fatal("layout read succeeded after revocation")
	}
}

func assertDisplayCatalogProjection(t *testing.T, raw []byte) {
	t.Helper()
	var result datadisplay.Result
	if err := json.Unmarshal(raw, &result); err != nil || result.Data == nil || result.Source != datadisplay.SourceCatalog {
		t.Fatalf("unexpected catalog response: %s (%v)", raw, err)
	}
	if got := result.Data.Rows; len(got) != 1 || got[0][1] != "apparel.dress.recommend" || strings.Contains(string(raw), "SYNTHETIC") ||
		strings.Contains(string(raw), "coding.patch.guide") || strings.Contains(string(raw), "digest") {
		t.Fatalf("catalog escaped the projection or binding: %s", raw)
	}
}

func connectDisplayClient(t *testing.T, url, token, version string, settings map[string]any) *mcp.ClientSession {
	t.Helper()
	caps := &mcp.ClientCapabilities{}
	if settings != nil {
		caps.AddExtension(datadisplay.Extension, settings)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "display-test", Version: "1"}, &mcp.ClientOptions{Capabilities: caps})
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: url, HTTPClient: &http.Client{Transport: bearerRT{token: token}},
	}, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}
