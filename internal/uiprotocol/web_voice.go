package uiprotocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

const (
	WebVoicePath         = "/web/voice"
	WebVoiceMaxBodyBytes = 1_400_000
	WebVoiceMaxPCMBytes  = 960_000
	WebVoiceMaxTextBytes = 32 << 10
)

type WebVoiceRequest struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	PCMBase64   string `json:"pcm_base64"`
}

type WebVoiceResponse struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	Text        string `json:"text"`
}

var errWebStringObject = errors.New("invalid request fields")

// DecodeWebVoiceRequest rejects ambiguous project identities before audio can be forwarded.
func DecodeWebVoiceRequest(raw []byte) (WebVoiceRequest, error) {
	var out WebVoiceRequest
	err := decodeWebStringObject(raw, map[string]*string{
		"instance_id": &out.InstanceID, "workspace_id": &out.WorkspaceID, "pcm_base64": &out.PCMBase64,
	}, "")
	return out, err
}

func decodeWebStringObject(raw []byte, fields map[string]*string, optionalEmpty string, optionalFields ...string) error {
	if !utf8.Valid(raw) {
		return errWebStringObject
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errWebStringObject
	}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		value := fields[name]
		var decoded *string
		if err != nil || !ok || value == nil || decoder.Decode(&decoded) != nil || decoded == nil ||
			(*decoded == "" && name != optionalEmpty) {
			return errWebStringObject
		}
		*value = *decoded
		delete(fields, name)
	}
	delete(fields, optionalEmpty)
	for _, field := range optionalFields {
		delete(fields, field)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return errWebStringObject
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errWebStringObject
	}
	return nil
}
