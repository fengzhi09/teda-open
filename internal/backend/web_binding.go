package backend

import (
	"encoding/base64"
	"net/http"

	"teda/internal/uiprotocol"
)

func (h *webAPIHandler) handleProjectBinding(w http.ResponseWriter, r *http.Request) {
	setWebNoCacheHeaders(w)
	if r.Method != http.MethodHead || r.RequestURI != uiprotocol.ProjectWebBindingPath ||
		r.Host != h.endpoint.host || r.ContentLength != 0 ||
		len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	nonces := r.Header.Values(uiprotocol.ProjectWebNonceHeader)
	proofs := r.Header.Values(uiprotocol.ProjectWebProofHeader)
	if len(nonces) != 1 || len(proofs) != 1 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(nonces[0])
	workspaceID := h.s.boardWorkspaceID()
	if err != nil || len(raw) != 32 || workspaceID == "" || h.s.isClosed() ||
		!constantTimeEqual(proofs[0], uiprotocol.ProjectWebProof(h.s.cfg.Token, "connect", nonces[0], h.s.instanceID, workspaceID)) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set(uiprotocol.ProjectWebProofHeader, uiprotocol.ProjectWebProof(h.s.cfg.Token, "accept", nonces[0], h.s.instanceID, workspaceID))
	w.WriteHeader(http.StatusNoContent)
}
