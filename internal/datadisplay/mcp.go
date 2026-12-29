package datadisplay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	DescribeTool = "teda_data_display_describe"
	QueryTool    = "teda_data_display_query"
	Extension    = "org.a2ui/ui"
	MIMEType     = "application/a2ui+json"
	CatalogID    = "https://teda.local/a2ui/data-display/v1/catalog.json"
	URIPrefix    = "a2ui://teda/data-display/v1/"

	wireVersion = "2026-07-28"
	legacyA2UI  = "a2ui"
	invalidKey  = "teda/data-display-invalid"
)

type layout struct {
	name, component, title, usage string
}

var layouts = [...]layout{
	{"table", "DataTable", "表格", "查阅精确值或并列查看不同字段。"},
	{"bar", "DataBar", "柱状图", "比较同一单位下的不同类别。"},
	{"line", "DataLine", "折线图", "观察有序趋势。按时间或业务顺序排列数据行。"},
}

func (l layout) uri() string { return URIPrefix + l.name }

func (l layout) surfaceID() string { return "teda-" + l.name }

func (l layout) json() string {
	return fmt.Sprintf(`[{"version":"1.0","createSurface":{"surfaceId":%q,"catalogId":%q}},{"version":"1.0","updateComponents":{"surfaceId":%q,"components":[{"id":"root","component":%q,"model":{"@path":"/data"}}]}}]`,
		l.surfaceID(), CatalogID, l.surfaceID(), l.component)
}

// Resources returns the versioned A2UI layouts available through resources/list.
func Resources() []*mcp.Resource {
	resources := make([]*mcp.Resource, 0, len(layouts))
	for _, l := range layouts {
		text := l.json()
		resources = append(resources, &mcp.Resource{
			URI: l.uri(), Name: l.name, Title: l.title, MIMEType: MIMEType,
			Size: int64(len(text)), Meta: mcp.Meta{"sha256": digest(text)},
		})
	}
	return resources
}

// Layout reads one of the fixed layout URIs.
func Layout(uri string) (*mcp.ReadResourceResult, bool) {
	for _, l := range layouts {
		if l.uri() == uri {
			text := l.json()
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
				{URI: uri, Text: text, MIMEType: MIMEType, Meta: mcp.Meta{"sha256": digest(text)}},
			}}, true
		}
	}
	return nil, false
}

func digest(text string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

// Advertise adds the fixed A2UI catalog to the server capabilities.
func Advertise(caps *mcp.ServerCapabilities) {
	caps.AddExtension(Extension, map[string]any{"agentCapabilities": map[string]any{
		"1.0": map[string]any{"supportedCatalogIds": []string{CatalogID}, "acceptsInlineCatalogs": false},
	}})
}

// QueryDescriptor describes the query for a host that provides dynamicSource.
func QueryDescriptor(dynamicSource string) *mcp.Tool {
	openWorld := false
	return &mcp.Tool{
		Name: QueryTool, Title: "查询展示数据",
		Description: "将获准的只读数据整理为表格、柱状图或折线图。先调用 teda_data_display_describe 查看字段和示例。",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &openWorld},
		InputSchema: querySchema(dynamicSource, false), OutputSchema: querySchema(dynamicSource, true),
	}
}

// FormatQuery returns the tool result with a text fallback for any client.
func FormatQuery(req *mcp.CallToolRequest, result *Result, resourcesEnabled bool) *mcp.CallToolResult {
	res := &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: fallback(result)}},
		StructuredContent: result,
	}
	if resourcesEnabled && supportsCatalog(req) {
		res.Meta = mcp.Meta{Extension: map[string]any{
			"resourceUri":                URIPrefix + result.Template,
			"mimeType":                   MIMEType,
			"structuredContentSurfaceId": "teda-" + result.Template,
		}}
	}
	return res
}

func fallback(result *Result) string {
	data := result.Data
	var out strings.Builder
	fmt.Fprintf(&out, "标题 %s\n", plain(data.Title))
	if result.Source == SourceInline {
		out.WriteString("来源为消息声明。")
	} else {
		out.WriteString("来源为当前授权范围内的查询。")
	}
	if data.SourceLabel != "" {
		fmt.Fprintf(&out, " %s", plain(data.SourceLabel))
	}
	if data.AsOf != "" {
		fmt.Fprintf(&out, "\n资料时间 %s", plain(data.AsOf))
	}
	if data.Summary != "" {
		fmt.Fprintf(&out, "\n摘要 %s", plain(data.Summary))
	}
	fmt.Fprintf(&out, "\n共 %d 行。", len(data.Rows))
	for _, col := range data.Columns {
		fmt.Fprintf(&out, " %s", plain(col.Label))
		if col.Unit != "" {
			fmt.Fprintf(&out, "（%s）", plain(col.Unit))
		}
	}
	if len(data.Rows) == 0 {
		out.WriteString("\n没有数据。")
		return out.String()
	}
	// Encode cell values as text on separate lines for tool-only clients.
	for _, row := range data.Rows {
		out.WriteString("\n")
		for index, cell := range row {
			if index > 0 {
				out.WriteString(" | ")
			}
			switch cell := cell.(type) {
			case nil:
				out.WriteString("无数据")
			case string:
				out.WriteString(plain(cell))
			default:
				fmt.Fprint(&out, cell)
			}
		}
	}
	return out.String()
}

func plain(value string) string {
	var out strings.Builder
	for _, r := range value {
		if r < ' ' || (r >= 0x7f && r <= 0x9f) {
			r = ' '
		}
		if strings.ContainsRune("\\`*_{}[]<>()#+-.!|~", r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}

func supportsCatalog(req *mcp.CallToolRequest) bool {
	var modern, legacy, session, sessionLegacy map[string]any
	modernProtocol := req.ProtocolVersion() >= wireVersion
	if modernProtocol {
		if caps := req.ClientCapabilities(); caps != nil {
			modern, _ = caps.Extensions[Extension].(map[string]any)
		}
	}
	if req.Params != nil {
		legacy, _ = req.Params.Meta[legacyA2UI].(map[string]any)
	}
	if !modernProtocol && req.Session != nil {
		if init := req.Session.InitializeParams(); init != nil && init.Capabilities != nil {
			session, _ = init.Capabilities.Extensions[Extension].(map[string]any)
			// The SDK stores nonstandard legacy capabilities in Experimental
			// when the client provides them there.
			sessionLegacy, _ = init.Capabilities.Experimental[legacyA2UI].(map[string]any)
		}
	}
	for _, settings := range []map[string]any{modern, legacy, session, sessionLegacy} {
		capabilities, present := settings["rendererCapabilities"]
		if !present {
			continue
		}
		versions, ok := capabilities.(map[string]any)
		if !ok {
			return false
		}
		if len(versions) == 0 {
			continue
		}
		version, _ := versions["1.0"].(map[string]any)
		catalogs, _ := version["supportedCatalogIds"].([]any)
		if slices.Contains(catalogs, any(CatalogID)) {
			return true
		}
		catalogs, _ = version["inlineCatalogs"].([]any)
		return slices.ContainsFunc(catalogs, func(entry any) bool {
			catalog, _ := entry.(map[string]any)
			return catalog["catalogId"] == CatalogID
		})
	}
	return modern != nil || session != nil
}

// Render uses the same query and resource handlers as the system service through a
// local MCP client connection. Only this host can supply project progress.
func Render(ctx context.Context, raw json.RawMessage, progress func(context.Context) (*Dataset, error)) (*Display, error) {
	if err := checkJSON(raw); err != nil {
		return nil, err
	}
	caps := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}, Resources: &mcp.ResourceCapabilities{}}
	Advertise(caps)
	server := mcp.NewServer(&mcp.Implementation{Name: "data_display_mcp", Version: "1"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{wireVersion}, Capabilities: caps,
	})
	sourceErrors := make(chan error, 1)
	var load func(context.Context) (*Dataset, error)
	if progress != nil {
		load = func(ctx context.Context) (*Dataset, error) {
			data, err := progress(ctx)
			if err != nil {
				sourceErrors <- err
				return nil, ErrUnavailable
			}
			return data, nil
		}
	}
	server.AddTool(QueryDescriptor(SourceProgress), func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result, err := Query(ctx, req.Params.Arguments, SourceProgress, load)
		if err != nil {
			failure := &mcp.CallToolResult{}
			if errors.Is(err, ErrInvalid) {
				failure.Meta = mcp.Meta{invalidKey: true}
				failure.SetError(err)
			} else {
				failure.SetError(ErrUnavailable)
			}
			return failure, nil
		}
		return FormatQuery(req, result, true), nil
	})
	for _, resource := range Resources() {
		server.AddResource(resource, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			result, found := Layout(req.Params.URI)
			if !found {
				return nil, ErrUnavailable
			}
			return result, nil
		})
	}

	clientCaps := &mcp.ClientCapabilities{}
	clientCaps.AddExtension(Extension, map[string]any{"rendererCapabilities": rendererSettings(CatalogID)})
	client := mcp.NewClient(&mcp.Implementation{Name: "teda-display-host", Version: "1"}, &mcp.ClientOptions{Capabilities: clientCaps})
	clientConn, serverConn := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverConn, nil)
	if err != nil {
		return nil, err
	}
	defer serverSession.Close()
	session, err := client.Connect(ctx, clientConn, &mcp.ClientSessionOptions{ProtocolVersion: wireVersion})
	if err != nil {
		return nil, err
	}
	defer session.Close()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: QueryTool, Arguments: raw})
	if err != nil {
		return nil, err
	}
	var text *mcp.TextContent
	if len(result.Content) > 0 {
		text, _ = result.Content[0].(*mcp.TextContent)
	}
	if result.IsError {
		if result.Meta[invalidKey] == true && text != nil {
			return nil, invalid(strings.TrimPrefix(text.Text, ErrInvalid.Error()+"。"))
		}
		select {
		case cause := <-sourceErrors:
			return nil, sourceError{cause}
		default:
			return nil, ErrUnavailable
		}
	}

	meta, _ := result.Meta[Extension].(map[string]any)
	uri, _ := meta["resourceUri"].(string)
	surface, _ := meta["structuredContentSurfaceId"].(string)
	if uri == "" || surface == "" || text == nil {
		return nil, ErrUnavailable
	}
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	if len(resource.Contents) != 1 || resource.Contents[0].URI != uri || resource.Contents[0].MIMEType != MIMEType {
		return nil, ErrUnavailable
	}
	layout := resource.Contents[0].Text
	var messages []json.RawMessage
	if err := json.Unmarshal([]byte(layout), &messages); err != nil {
		return nil, err
	}
	update, err := json.Marshal(map[string]any{"version": "1.0", "updateDataModel": map[string]any{
		"surfaceId": surface, "path": "/", "value": result.StructuredContent,
	}})
	if err != nil {
		return nil, err
	}
	return &Display{TemplateURI: uri, TemplateSHA256: digest(layout), Text: text.Text, Messages: append(messages, update)}, nil
}

type sourceError struct{ cause error }

func (e sourceError) Error() string   { return ErrUnavailable.Error() }
func (e sourceError) Unwrap() []error { return []error{ErrUnavailable, e.cause} }
