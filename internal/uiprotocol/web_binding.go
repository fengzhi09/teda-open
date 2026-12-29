package uiprotocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
)

const (
	ProjectWebBindingPath = "/internal/web/project-bind"
	ProjectWebNonceHeader = "X-Teda-Project-Nonce"
	ProjectWebProofHeader = "X-Teda-Project-Proof"
)

// ProjectWebProof binds a direction, connection nonce, instance, and workspace to the host credential.
func ProjectWebProof(token, direction, nonce, instanceID, workspaceID string) string {
	fields, _ := json.Marshal([]string{"teda-web-project-v1", direction, nonce, instanceID, workspaceID})
	proof := hmac.New(sha256.New, []byte(token))
	proof.Write(fields)
	return base64.RawURLEncoding.EncodeToString(proof.Sum(nil))
}
