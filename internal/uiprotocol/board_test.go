package uiprotocol

import (
	"encoding/json"
	"testing"
	"time"
)

func TestBoardTrustedSecretHostCapabilitiesStrictDecode(t *testing.T) {
	caps := BoardCapabilities{
		Available: true,
		Suites: []BoardSuiteInfo{
			{SuiteID: SuiteCodingID, SuiteRevision: SuiteCodingRevision, Name: "预置编码套件", Mode: "DAG", Summary: "摘要", StatusLabel: "实验样品"},
		},
		TrustedSecretHost: &BoardTrustedSecretHostCapabilities{
			Enabled:         true,
			Connected:       true,
			ReceiverService: "local-vault",
			AllowedKinds:    []string{"passwd", "auth-key"},
			MaxTTLSeconds:   300,
			WebHandoffOnly:  true,
		},
	}
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal BoardCapabilities: %v", err)
	}
	var decoded BoardCapabilities
	if err := DecodeStrict(raw, &decoded); err != nil {
		t.Fatalf("DecodeStrict valid BoardCapabilities: %v", err)
	}
	if decoded.TrustedSecretHost == nil || !decoded.TrustedSecretHost.Enabled || !decoded.TrustedSecretHost.Connected ||
		decoded.TrustedSecretHost.ReceiverService != "local-vault" || !decoded.TrustedSecretHost.WebHandoffOnly {
		t.Fatalf("decoded TrustedSecretHost mismatch: %+v", decoded.TrustedSecretHost)
	}

	// 严禁把 sink_id、socket_path 等敏感或内部宿主字段塞入 BoardCapabilities。
	bad := `{"available":true,"suites":[],"trusted_secret_host":{"enabled":true,"connected":true,"sink_id":"leak"}}`
	var badDst BoardCapabilities
	if err := DecodeStrict([]byte(bad), &badDst); err == nil {
		t.Fatalf("BoardCapabilities 不应接受未知字段 sink_id")
	}
}

func TestBoardSecretMetaDeliveryStateStrictDecode(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	q := BoardQuestion{
		ID:               "q-sec-1",
		GoalID:           "g-1",
		GoalRevision:     3,
		QuestionRevision: 1,
		Kind:             "secret",
		KindLabel:        "凭据",
		Prompt:           "请输入一次性令牌",
		Status:           "pending",
		Secret: &BoardSecretMeta{
			Kind:            "auth-key",
			ReceiverService: "qa-vault",
			Purpose:         "验证未确认交付状态投影",
			TTLSeconds:      120,
			DeliveryState:   SecretDeliveryStateUncertain,
			DeliveryID:      "dlv_0123456789abcdef",
			AttemptedAt:     &now,
		},
	}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatalf("marshal BoardQuestion: %v", err)
	}
	var decoded BoardQuestion
	if err := DecodeStrict(raw, &decoded); err != nil {
		t.Fatalf("DecodeStrict valid BoardQuestion with secret delivery state: %v", err)
	}
	if decoded.Secret == nil || decoded.Secret.DeliveryState != SecretDeliveryStateUncertain ||
		decoded.Secret.DeliveryID != "dlv_0123456789abcdef" || decoded.Secret.AttemptedAt == nil || !decoded.Secret.AttemptedAt.Equal(now) {
		t.Fatalf("decoded BoardSecretMeta mismatch: %+v", decoded.Secret)
	}

	// 严禁把明文字段或内部 sink_id 塞入 BoardSecretMeta。
	bad := `{"kind":"auth-key","receiver_service":"qa-vault","purpose":"x","ttl_seconds":60,"secret_value":"LEAK"}`
	var badMeta BoardSecretMeta
	if err := DecodeStrict([]byte(bad), &badMeta); err == nil {
		t.Fatalf("BoardSecretMeta 不应接受未知字段 secret_value")
	}
}
