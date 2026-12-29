package main

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	"teda/internal/uiprotocol"
)

func checkProjectResource(w http.ResponseWriter, p webProjectBinding, body []byte) bool {
	req, err := uiprotocol.DecodeWebResourceRequest(body)
	switch {
	case err != nil:
		writeProjectProblem(w, p.info.InstanceID, 400, uiprotocol.CodeInvalidArgument, "资源请求格式无效。")
	case req.WorkspaceID != p.info.WorkspaceID:
		writeProjectProblem(w, p.info.InstanceID, 403, uiprotocol.CodeAccessDenied, "资源请求所属工程不匹配。")
	case req.InstanceID != p.info.InstanceID:
		writeProjectProblem(w, p.info.InstanceID, 409, uiprotocol.CodeBackendChanged, "资源请求的后台实例已变更。")
	default:
		return true
	}
	return false
}

func (h *webProjectsHandler) forwardProjectResource(w http.ResponseWriter, p webProjectBinding, resp *http.Response) {
	for _, key := range []string{"Content-Type", "Content-Disposition", "Content-Length", "Cache-Control", "X-Content-Type-Options", uiprotocol.WebResourceInstanceHeader, uiprotocol.WebResourceWorkspaceHeader} {
		if len(resp.Header.Values(key)) != 1 {
			writeProjectUnavailable(w, p.info.InstanceID)
			return
		}
	}
	disposition, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	if err != nil || disposition != "attachment" || params["filename"] == "" || resp.Header.Get(uiprotocol.WebResourceInstanceHeader) != p.info.InstanceID || resp.Header.Get(uiprotocol.WebResourceWorkspaceHeader) != p.info.WorkspaceID || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" || len(resp.Header.Values("Set-Cookie")) != 0 {
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	size, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	if err != nil || size < 0 || size > uiprotocol.WebResourceMaxBytes {
		writeProjectUnavailable(w, p.info.InstanceID)
		return
	}
	for _, key := range []string{"Content-Type", "Content-Disposition", "Cache-Control", "X-Content-Type-Options", "Content-Security-Policy", uiprotocol.WebResourceInstanceHeader, uiprotocol.WebResourceWorkspaceHeader} {
		w.Header().Set(key, resp.Header.Get(key))
	}
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, resp.Body, size)
}
