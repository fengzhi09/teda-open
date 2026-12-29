package uiprotocol

import "testing"

func TestDecodeWebProjectCreateLocation(t *testing.T) {
	const base = `{"instance_id":"instance","workspace_id":"workspace","command_id":"command","objective":"write code"`
	for _, tc := range []struct {
		name, extra, ref, folder string
	}{
		{name: "omitted"},
		{name: "suggestion", extra: `,"location_ref":"ref"`, ref: "ref"},
		{name: "custom", extra: `,"location_ref":"ref","location_name":"我的工程"`, ref: "ref", folder: "我的工程"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, err := DecodeWebProjectCreateRequest([]byte(base + tc.extra + "}"))
			if err != nil || in.LocationRef != tc.ref || in.LocationName != tc.folder {
				t.Fatalf("DecodeWebProjectCreateRequest = %+v, %v", in, err)
			}
		})
	}
	for _, extra := range []string{
		`,"location_name":"folder"`,
		`,"location_ref":null`,
		`,"location_ref":""`,
		`,"location_ref":7`,
		`,"location_ref":"ref","location_ref":"other"`,
		`,"location_ref":"ref","location_name":"foo","location_name":null`,
		`,"location_ref":"ref","location_name":""`,
		`,"location_ref":"ref","location_path":"/tmp"`,
	} {
		if _, err := DecodeWebProjectCreateRequest([]byte(base + extra + "}")); err == nil {
			t.Errorf("accepted invalid fields %s", extra)
		}
	}
}
