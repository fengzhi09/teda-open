package uiprotocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

const FuncDataDisplayRead = "ui.data_display.read"

type DataDisplayReadArgs struct {
	APIVersion  string          `json:"api_version"`
	RequestID   string          `json:"request_id"`
	InstanceID  string          `json:"instance_id"`
	WorkspaceID string          `json:"workspace_id"`
	Query       json.RawMessage `json:"query"`
}

type DataDisplayReadOut struct {
	Base
	WorkspaceID    string            `json:"workspace_id"`
	TemplateURI    string            `json:"template_uri"`
	TemplateSHA256 string            `json:"template_sha256"`
	Messages       []json.RawMessage `json:"messages"`
	Text           string            `json:"text"`
}

// DecodeDataDisplayReadArgs 拒绝重复或非规范字段名，保留 query 的原始内容交给 MCP 校验。
func DecodeDataDisplayReadArgs(raw []byte) (DataDisplayReadArgs, error) {
	var out DataDisplayReadArgs
	fields := map[string]any{
		"api_version": &out.APIVersion, "request_id": &out.RequestID,
		"instance_id": &out.InstanceID, "workspace_id": &out.WorkspaceID, "query": &out.Query,
	}
	if err := decodeExactFields(raw, fields); err != nil {
		return out, err
	}
	query := bytes.TrimSpace(out.Query)
	if out.APIVersion == "" || out.RequestID == "" || len(out.RequestID) > 64 ||
		out.InstanceID == "" || out.WorkspaceID == "" || len(query) == 0 || query[0] != '{' {
		return out, errReadFields
	}
	return out, nil
}

var errReadFields = errors.New("只读请求字段无效")

func decodeExactFields(raw []byte, fields map[string]any) error {
	if !utf8.Valid(raw) {
		return errReadFields
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return errReadFields
	}
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		dest := fields[name]
		if err != nil || !ok || dest == nil || dec.Decode(dest) != nil {
			return errReadFields
		}
		delete(fields, name)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return errReadFields
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errReadFields
	}
	return nil
}
