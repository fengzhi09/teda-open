package promptadmin

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/roleprompt"
)

var errEvaluationFields = errors.New("incorrect evaluation fields")

func (s *Server) evaluationInfo(w http.ResponseWriter) {
	type evaluationInfo struct {
		Enabled   bool   `json:"enabled"`
		Model     string `json:"model,omitempty"`
		Samples   int    `json:"samples,omitempty"`
		Seconds   int    `json:"timeout_seconds,omitempty"`
		PerCallMS int64  `json:"per_call_timeout_ms,omitempty"`
		Pricing   bool   `json:"pricing_available"`
	}
	var info evaluationInfo
	if e := s.evaluation; e != nil {
		info = evaluationInfo{
			Enabled: true, Model: e.modelName, Samples: len(e.cases), Seconds: int(e.timeout.Seconds()),
			Pricing: e.price.InputRate > 0 && e.price.OutputRate > 0, PerCallMS: e.callTimeout().Milliseconds(),
		}
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) evaluate(w http.ResponseWriter, r *http.Request, role string) {
	if len(r.Header.Values("Authorization")) != 1 || len(r.Header.Values("Origin")) != 1 ||
		r.Header.Get("Origin") != "http://"+s.host {
		writeError(w, http.StatusForbidden, "请求被拒绝")
		return
	}
	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 1 || len(site) == 1 && site[0] != "same-origin" {
		writeError(w, http.StatusForbidden, "请求被拒绝")
		return
	}
	if r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeError(w, http.StatusBadRequest, "评测地址无效")
		return
	}
	e := s.evaluation
	if e == nil {
		writeError(w, http.StatusServiceUnavailable, "启动管理页面时未配置评测")
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil || media != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "需要 application/json")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(15 * time.Second))
	expected, text, err := readEvaluationInput(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "请求过大")
			return
		}
		writeError(w, http.StatusBadRequest, "评测请求须提供基线摘要与候选正文")
		return
	}
	if err := roleprompt.Validate(text); err != nil {
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), "roleprompt: "))
		return
	}
	base, err := roleprompt.Load(s.dir, role)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取基线失败")
		return
	}
	if base.SHA256 != expected {
		writeError(w, http.StatusConflict, "基线已被修改，请重新读取后再评测")
		return
	}
	candidateSHA := evaluationDigest(text)
	if candidateSHA == base.SHA256 {
		writeError(w, http.StatusBadRequest, "请先编辑候选草稿")
		return
	}
	key := evaluationDigest(role + ":" + expected + ":" + candidateSHA + ":" + e.suiteSHA + ":" + e.modelName + ":" + e.timeout.String() + ":" + e.callTimeout().String())
	run, fresh, status := e.begin(key)
	if status != http.StatusOK {
		writeError(w, status, "已有评测进行中，或本次管理会话的评测次数已用完")
		return
	}
	if fresh {
		s.runEvaluation(r.Context(), e, role, base, text, candidateSHA, key, run)
	}
	select {
	case <-r.Context().Done():
		return
	case <-run.done:
		switch {
		case run.failed:
			writeError(w, http.StatusInternalServerError, "评测后无法核对基线")
		case run.stale:
			writeError(w, http.StatusConflict, "评测期间基线已被修改，请重新读取后再评测")
		default:
			writeJSON(w, http.StatusOK, run.result)
		}
	}
}

func (s *Server) runEvaluation(requestContext context.Context, e *Evaluation, role string, base roleprompt.Snapshot, text, candidateSHA, key string, run *evaluationRun) {
	// Refreshing the editor leaves an accepted run available to replay without a second model call.
	defer e.complete(run)
	run.failed = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(requestContext), e.timeout)
	defer cancel()
	run.result = e.compare(ctx, role, key, base, text, candidateSHA)
	current, err := roleprompt.Load(s.dir, role)
	run.failed = err != nil
	run.stale = current.SHA256 != base.SHA256
}

func readEvaluationInput(r io.Reader) (string, string, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return "", "", err
	}
	if !utf8.Valid(raw) {
		return "", "", errEvaluationFields
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return "", "", errEvaluationFields
	}
	fields := make(map[string]string, 2)
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || name != "expected" && name != "text" {
			return "", "", errEvaluationFields
		}
		if _, duplicate := fields[name]; duplicate {
			return "", "", errEvaluationFields
		}
		var value *string
		if err := dec.Decode(&value); err != nil || value == nil {
			return "", "", errEvaluationFields
		}
		fields[name] = *value
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return "", "", errEvaluationFields
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return "", "", errEvaluationFields
	}
	sha, err := hex.DecodeString(fields["expected"])
	if err != nil || len(sha) != 32 || fields["expected"] != strings.ToLower(fields["expected"]) || len(fields) != 2 {
		return "", "", errEvaluationFields
	}
	return fields["expected"], fields["text"], nil
}
