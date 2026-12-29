package datadisplay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const inlineBar = `{"version":1,"template":"bar","source":"inline","data":{"title":"可用库存","source_label":"<svg>","columns":[{"label":"颜色","type":"text"},{"label":"件数","type":"number","unit":"件"}],"rows":[["白色",0],["红色",-12],["黑色",null]]}}`

func TestRenderReadsFixedLayoutAndPreservesData(t *testing.T) {
	ctx := context.Background()
	view, err := Render(ctx, json.RawMessage(inlineBar), func(context.Context) (*Dataset, error) {
		t.Error("inline display triggered a project query")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantLayout := `[{"version":"1.0","createSurface":{"surfaceId":"teda-bar","catalogId":"https://teda.local/a2ui/data-display/v1/catalog.json"}},{"version":"1.0","updateComponents":{"surfaceId":"teda-bar","components":[{"id":"root","component":"DataBar","model":{"@path":"/data"}}]}}]`
	if view.TemplateURI != URIPrefix+"bar" || view.TemplateSHA256 != digest(wantLayout) || len(view.Messages) != 3 {
		t.Fatalf("unexpected layout %#v", view)
	}
	gotLayout, err := json.Marshal(view.Messages[:2])
	if err != nil || string(gotLayout) != wantLayout {
		t.Fatalf("unexpected layout messages: %s (%v)", gotLayout, err)
	}
	var model struct {
		Version string `json:"version"`
		Update  struct {
			Path      string `json:"path"`
			SurfaceID string `json:"surfaceId"`
			Value     Result `json:"value"`
		} `json:"updateDataModel"`
	}
	if err := json.Unmarshal(view.Messages[2], &model); err != nil {
		t.Fatal(err)
	}
	if model.Version != "1.0" || model.Update.Path != "/" || model.Update.SurfaceID != "teda-bar" {
		t.Fatalf("unexpected data model %s", view.Messages[2])
	}
	data, err := json.Marshal(model.Update.Value.Data)
	if err != nil || !strings.Contains(string(data), `[["白色",0],["红色",-12],["黑色",null]]`) {
		t.Fatalf("data values changed: %s (%v)", data, err)
	}
	if strings.Contains(view.Text, "<svg>") || !strings.Contains(view.Text, "消息声明") || !strings.Contains(view.Text, "无数据") {
		t.Fatalf("unexpected fallback %q", view.Text)
	}
}

func TestRenderValidatesBeforeProgress(t *testing.T) {
	ctx := context.Background()
	requests := []string{
		`{"version":1,"template":"line","source":"project_progress"}`,
		`{"version":1,"template":"bar","source":"project_progress","workspace_id":"wrong"}`,
		`{"version":1,"template":"bar","source":"project_progress","data":null}`,
		`{"version":1,"template":"bar","source":"project_progress","version":2}`,
		`{"version":1,"template":"bar","source":"resource_catalog"}`,
		strings.Replace(inlineBar, `"白色",0`, `"白色","0"`, 1),
		strings.Replace(inlineBar, `"白色",0`, `"白色",9007199254740992`, 1),
		strings.Replace(inlineBar, `"白色",0`, `"白色"`, 1),
		strings.Replace(inlineBar, `"件数"`, `"颜色"`, 1),
		strings.Replace(inlineBar, `"可用库存"`, `"`+strings.Repeat("字", 101)+`"`, 1),
		strings.Repeat(" ", MaxBytes) + inlineBar,
	}
	for _, raw := range requests {
		_, err := Render(ctx, json.RawMessage(raw), func(context.Context) (*Dataset, error) {
			t.Error("invalid input triggered a project query")
			return nil, nil
		})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("expected ErrInvalid for %.120q, got %v", raw, err)
		}
	}
	calls := 0
	const progress = `{"version":1,"template":"table","source":"project_progress"}`
	view, err := Render(ctx, json.RawMessage(progress), func(context.Context) (*Dataset, error) {
		calls++
		return &Dataset{Title: "进度", Columns: []Column{{Label: "状态", Type: "text"}}, Rows: [][]any{}}, nil
	})
	if err != nil || calls != 1 || !strings.Contains(view.Text, "没有数据") || !strings.Contains(string(view.Messages[2]), `"rows":[]`) {
		t.Fatalf("unexpected project progress: %#v %d %v", view, calls, err)
	}
	_, err = Render(ctx, json.RawMessage(progress), func(context.Context) (*Dataset, error) {
		return nil, errors.New("private details")
	})
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "private details") {
		t.Fatalf("unexpected source error: %v", err)
	}
}

func TestDisplayNumberBounds(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"9007199254740991.25", false},
		{"-9007199254740991.25", false},
		{"9.00719925474099125e15", false},
		{"9007199254740992000e-3", false},
		{"2.4e-324", false},
		{"-1e-400", false},
		{"1e+999999999999999999999999999999999", false},
		{"1e-999999999999999999999999999999999", false},
		{"9007199254740991", true},
		{"-9007199254740991.000", true},
		{"9007199254740990.9999", true},
		{"90071992547409910e-1", true},
		{"-9.007199254740991E+15", true},
		{"0.125", true},
		{"-1.25e-3", true},
		{"2.5e-324", true},
		{"0", true},
		{"-0", true},
		{"0e-999999999999999999999999999999999", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			raw := json.RawMessage(strings.Replace(inlineBar, `"白色",0`, `"白色",`+tc.value, 1))
			result, queryErr := Query(ctx, raw, "", nil)
			view, renderErr := Render(ctx, raw, nil)
			if !tc.valid {
				if !errors.Is(queryErr, ErrInvalid) || !errors.Is(renderErr, ErrInvalid) {
					t.Fatalf("expected ErrInvalid from Query and Render, got %v and %v", queryErr, renderErr)
				}
				return
			}
			if queryErr != nil || renderErr != nil {
				t.Fatalf("expected valid number in Query and Render, got %v and %v", queryErr, renderErr)
			}
			if result.Data.Rows[0][1] != json.Number(tc.value) || !strings.Contains(string(view.Messages[2]), `["白色",`+tc.value+`]`) {
				t.Fatalf("number changed during display encoding: %s", view.Messages[2])
			}
		})
	}
}
