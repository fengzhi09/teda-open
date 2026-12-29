package verification

import (
	"bytes"
	"strconv"
	"strings"

	"teda/internal/patchtext"
)

const candidateExportPresetsFile = "export_presets.cfg"

type godotPreset struct {
	name    string
	options map[string]string
}

// parseCandidateExportPreset selects the exact named preset for the platform or the sole preset of that platform,
// and validates the preset name and section structure.
func parseCandidateExportPreset(raw []byte, want, platform string) (godotPreset, error) {
	bad := func(code string) (godotPreset, error) { return godotPreset{}, exportErr("preset", code, 0) }
	if len(raw) == 0 || len(raw) > candidateExportMaxPresetsBytes {
		return bad("preset_invalid")
	}
	type entry struct{ fields, options map[string]string }
	presets, inOptions := map[int]*entry{}, false
	var cur *entry
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == ';' {
			continue
		}
		if line[0] == '[' && line[len(line)-1] == ']' {
			cur, inOptions = nil, false
			if rest, ok := strings.CutPrefix(strings.Trim(line, "[]"), "preset."); ok {
				num, tail, _ := strings.Cut(rest, ".")
				if idx, err := strconv.Atoi(num); err == nil && idx >= 0 {
					if presets[idx] == nil {
						presets[idx] = &entry{map[string]string{}, map[string]string{}}
					}
					cur, inOptions = presets[idx], tail == "options"
				}
			}
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || cur == nil {
			continue
		}
		if parsed, isStr := parseGodotConfigString([]byte(strings.TrimSpace(value))); isStr {
			value = parsed
		}
		if inOptions {
			cur.options[strings.TrimSpace(key)] = value
		} else {
			cur.fields[strings.TrimSpace(key)] = value
		}
	}
	var chosen *entry
	for _, p := range presets {
		if p.fields["platform"] != platform || (want != "" && p.fields["name"] != want) {
			continue
		}
		if chosen != nil {
			return bad("preset_ambiguous")
		}
		chosen = p
	}
	if chosen == nil {
		if want != "" {
			return bad("preset_not_found")
		}
		return bad("preset_missing")
	}
	name := chosen.fields["name"]
	if name == "" || len(name) > candidateExportPresetNameMaxLen || strings.TrimSpace(name) != name || invalidExportRune(name) {
		return bad("preset_name")
	}
	return godotPreset{name, chosen.options}, nil
}

// parseAndroidExportPreset selects the exact named Android preset or the sole Android preset,
// rejecting custom templates, Gradle builds, project keystores, non-APK formats and unsafe export paths.
func parseAndroidExportPreset(raw []byte, want string) (godotPreset, error) {
	chosen, err := parseCandidateExportPreset(raw, want, "Android")
	if err != nil {
		return godotPreset{}, err
	}
	bad := func(code string) (godotPreset, error) { return godotPreset{}, exportErr("preset", code, 0) }
	if chosen.options["package/unique_name"] == "" {
		return bad("preset_package")
	}
	if chosen.options["gradle_build/use_gradle_build"] == "true" {
		return bad("preset_gradle")
	}
	if format, ok := chosen.options["gradle_build/export_format"]; ok && format != "0" {
		return bad("preset_format")
	}
	if chosen.options["custom_template/debug"] != "" || chosen.options["custom_template/release"] != "" {
		return bad("preset_custom_template")
	}
	for key, value := range chosen.options {
		if strings.HasPrefix(key, "keystore/") && value != "" {
			return bad("preset_keystore")
		}
	}
	if p := chosen.options["export_path"]; p != "" && (!strings.HasSuffix(p, ".apk") || patchtext.ValidateRelPath(p) != nil) {
		return bad("preset_export_path")
	}
	return chosen, nil
}

// parseWebExportPreset requires an authorized Web preset and honors its candidate template/runtime settings,
// rejecting custom templates or HTML shells and unsafe export paths.
func parseWebExportPreset(raw []byte, want string) (godotPreset, error) {
	chosen, err := parseCandidateExportPreset(raw, want, "Web")
	if err != nil {
		return godotPreset{}, err
	}
	bad := func(code string) (godotPreset, error) { return godotPreset{}, exportErr("preset", code, 0) }
	if chosen.options["custom_template/debug"] != "" || chosen.options["custom_template/release"] != "" ||
		chosen.options["html/custom_html_shell"] != "" {
		return bad("preset_custom_template")
	}
	if p := chosen.options["export_path"]; p != "" {
		if !strings.HasSuffix(strings.ToLower(p), ".html") || patchtext.ValidateRelPath(p) != nil {
			return bad("preset_export_path")
		}
		for _, seg := range strings.Split(p, "/") {
			if strings.HasPrefix(seg, ".") {
				return bad("preset_export_path")
			}
		}
	}
	return chosen, nil
}

func invalidExportRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '"' {
			return true
		}
	}
	return false
}

func parseGodotConfigString(raw []byte) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	body := raw[1 : len(raw)-1]
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i+1 >= len(body) {
			b.WriteByte(body[i])
			continue
		}
		i++
		switch body[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '"', '\\':
			b.WriteByte(body[i])
		default:
			b.WriteString("\\" + string(body[i]))
		}
	}
	return b.String(), true
}

func firstExportLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > 120 || invalidExportRune(line) {
			return ""
		}
		return line
	}
	return ""
}
