package datadisplay

import (
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
)

func object(fields map[string]*jsonschema.Schema, required ...string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object", Properties: fields, Required: required,
		AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}},
	}
}

func textField(max int) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", MaxLength: new(max)}
}

func datasetSchema() *jsonschema.Schema {
	column := object(map[string]*jsonschema.Schema{
		"label": textField(48), "type": {Type: "string", Enum: []any{"text", "number"}},
		"unit": textField(16), "description": textField(120),
	}, "label", "type")

	cell := &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
		textField(256), {Type: "number", Minimum: new(float64(-maxNumber)), Maximum: new(float64(maxNumber))}, {Type: "null"},
	}}
	row := &jsonschema.Schema{Type: "array", Items: cell, MinItems: new(1), MaxItems: new(maxColumns)}
	return object(map[string]*jsonschema.Schema{
		"title": textField(100), "summary": textField(240), "source_label": textField(120), "as_of": textField(64),
		"columns": {Type: "array", Items: column, MinItems: new(1), MaxItems: new(maxColumns)},
		"rows":    {Type: "array", Items: row, MaxItems: new(MaxRows)},
	}, "title", "columns", "rows")
}

func querySchema(dynamicSource string, output bool) *jsonschema.Schema {
	templates := make([]any, 0, len(layouts))
	for _, l := range layouts {
		templates = append(templates, l.name)
	}
	sources := []any{SourceInline}
	if dynamicSource != "" {
		sources = append(sources, dynamicSource)
	}
	schema := object(map[string]*jsonschema.Schema{
		"version":  {Type: "integer", Description: "展示协议版本", Enum: []any{Version}},
		"template": {Type: "string", Description: "展示模板（表格、柱状图或折线图）", Enum: templates},
		"source":   {Type: "string", Description: "数据来源，选择内联数据或获准的只读来源", Enum: sources},
		"data":     datasetSchema(),
	}, "version", "template", "source")
	schema.Properties["data"].Description = "展示数据，包含标题、列与行"
	if output || dynamicSource == "" {
		schema.Required = append(schema.Required, "data")
	}
	if dynamicSource != "" {
		allowed := []any{"table"}
		if dynamicSource == SourceProgress {
			allowed = append(allowed, "bar")
		}
		schema.If = &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"source": {Enum: []any{dynamicSource}}}}
		schema.Then = &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"template": {Enum: allowed}}}
		if !output {
			schema.Properties["data"].Description = "内联时必填，使用只读来源时请省略"
			schema.Then.Not = &jsonschema.Schema{Required: []string{"data"}}
			schema.Else = &jsonschema.Schema{Required: []string{"data"}}
		}
	}
	return schema
}

func rendererSettings(catalogs ...string) map[string]any {
	return map[string]any{"1.0": map[string]any{"supportedCatalogIds": slices.Clone(catalogs)}}
}
