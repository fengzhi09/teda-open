package backend

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

func TestUIFitQueryEvidenceJSON(t *testing.T) {
	input := []presales.FitQueryEvidence{
		{
			ID: "fit-1", Purpose: "current", Revision: "2", AsOf: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
			Observations: []presales.FitObservation{
				{Style: "D17", Color: "白", Size: "M", SKU: "white-m", Receipt: "receipt", Guide: "guide",
					GuideRevision: "1", Band: &presales.FitBand{Chest: []int{86, 90}, Waist: []int{70, 74}}, State: "in_stock"},
				{Style: "D17", State: "unknown"},
			},
		},
		{ID: "empty", Observations: []presales.FitObservation{}},
		{ID: "absent"},
	}
	got, err := json.Marshal(protocolFitQueries(input))
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"id":"fit-1","purpose":"current","revision":"2","as_of":"2026-12-18T00:00:00Z","observations":[{"style":"D17","color":"白","size":"M","sku":"white-m","receipt":"receipt","guide":"guide","guide_revision":"1","band":{"chest":[86,90],"waist":[70,74]},"state":"in_stock"},{"style":"D17","state":"unknown"}]},{"id":"empty","purpose":"","revision":"","as_of":"0001-01-01T00:00:00Z","observations":[]},{"id":"absent","purpose":"","revision":"","as_of":"0001-01-01T00:00:00Z","observations":null}]`
	if string(got) != want {
		t.Fatalf("查询证据线上格式变化：got=%s want=%s", got, want)
	}
	var out []uiprotocol.PresalesFitQueryEvidence
	if err := json.Unmarshal(got, &out); err != nil || !reflect.DeepEqual(out, protocolFitQueries(input)) {
		t.Fatalf("查询证据无法无损往返：out=%+v err=%v", out, err)
	}
}
