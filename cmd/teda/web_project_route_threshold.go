package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"teda/internal/backend"
	"teda/internal/filelock"
	"teda/internal/l4route"
	"teda/internal/privatepath"
	"teda/internal/uiprotocol"
)

type webRouteThreshold struct {
	InstanceID  string `json:"instance_id"`
	WorkspaceID string `json:"workspace_id"`
	Threshold   int    `json:"threshold"`
}

func (h *webProjectsHandler) effectiveRouteThreshold() int {
	if h.routeThreshold == nil {
		return l4route.DefaultThreshold
	}
	return *h.routeThreshold
}

func (h *webProjectsHandler) routeThresholdPath() string {
	return filepath.Join(filepath.Dir(h.creation.disk), "route-threshold.json")
}

func (h *webProjectsHandler) loadRouteThreshold() error {
	path := h.routeThresholdPath()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !privatepath.Private(path, info) {
		return errors.New("归属评分阈值文件须为私有普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("归属评分阈值文件已被替换")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 17))
	if err != nil {
		return err
	}
	var threshold *int
	if len(raw) > 16 || json.Unmarshal(raw, &threshold) != nil || threshold == nil || !validRouteThreshold(*threshold) {
		return errors.New("归属评分阈值须为 0 至 100 的整数")
	}
	h.routeThreshold = threshold
	return nil
}

func validRouteThreshold(value int) bool {
	return value >= 0 && value <= 100
}

func decodeWebRouteThreshold(body []byte) (webRouteThreshold, bool) {
	var req webRouteThreshold
	if !utf8.Valid(body) {
		return req, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return req, false
	}
	fields := map[string]any{
		"instance_id":  &req.InstanceID,
		"workspace_id": &req.WorkspaceID,
		"threshold":    &req.Threshold,
	}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		target := fields[name]
		var raw json.RawMessage
		if err != nil || !ok || target == nil || decoder.Decode(&raw) != nil || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, target) != nil {
			return req, false
		}
		delete(fields, name)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return req, false
	}
	return req, errors.Is(decoder.Decode(new(any)), io.EOF) &&
		req.InstanceID != "" && req.WorkspaceID != "" && validRouteThreshold(req.Threshold)
}

func (h *webProjectsHandler) setRouteThreshold(w http.ResponseWriter, r *http.Request, creator webProjectBinding, cookie string, body []byte) {
	instance := creator.info.InstanceID
	in, ok := decodeWebRouteThreshold(body)
	switch {
	case !ok:
		writeProjectProblem(w, instance, http.StatusBadRequest, uiprotocol.CodeInvalidArgument, "请提供后台实例、工作空间和 0 至 100 的整数阈值。")
		return
	case in.WorkspaceID != creator.info.WorkspaceID:
		writeProjectProblem(w, instance, http.StatusForbidden, uiprotocol.CodeAccessDenied, "阈值请求与当前工作空间不匹配。")
		return
	case in.InstanceID != instance:
		writeProjectUnavailable(w, instance)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if verifyCreatorSession(ctx, w, creator, cookie, r.Header.Get(backend.WebCSRFHeader)).IsZero() {
		return
	}

	h.mu.Lock()
	path := h.routeThresholdPath()
	err := writeProjectState(path, []byte(strconv.Itoa(in.Threshold)))
	if err == nil {
		if h.effectiveRouteThreshold() != in.Threshold {
			clear(h.routeConfirmations)
		}
		h.routeThreshold = &in.Threshold
		err = filelock.SyncDir(filepath.Dir(path))
	}
	h.mu.Unlock()
	if err != nil {
		writeProjectProblem(w, instance, http.StatusInternalServerError, uiprotocol.CodeInternal, "无法确认归属评分阈值已保存。")
		return
	}
	writeProjectJSON(w, in)
}
