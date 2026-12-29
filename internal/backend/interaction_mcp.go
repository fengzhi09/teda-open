package backend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/interactionbridge"
	"teda/internal/uiprotocol"
)

const (
	maxInteractionMCPLeases = 64
	defaultBridgeClientID   = "teda-mcp"
)

type interactionMCPLeaseRecord struct {
	leaseID        string
	instanceID     string
	workspaceID    string
	goalID         string
	goalRevision   uint64
	projectID      string
	subject        string
	runID          string
	stepID         string
	clientID       string
	allowPropose   bool
	allowReceipt   bool
	allowedDrivers []string
	createdAt      time.Time
	expiresAt      time.Time
	revoked        bool
}

type interactionMCPBridgeStore struct {
	instanceID string
	mu         sync.Mutex
	nowFn      func() time.Time
	leases     map[[32]byte]interactionMCPLeaseRecord
}

var (
	interactionMCPStoresMu sync.Mutex
	interactionMCPStores   = map[string]*interactionMCPBridgeStore{}
)

func (s *Service) interactionMCPStore() *interactionMCPBridgeStore {
	if s == nil || s.isClosed() || s.interactionCtx == nil || s.interactionCtx.Err() != nil {
		return nil
	}
	interactionMCPStoresMu.Lock()
	defer interactionMCPStoresMu.Unlock()
	if s.isClosed() || s.interactionCtx.Err() != nil {
		delete(interactionMCPStores, s.instanceID)
		return nil
	}
	if st, ok := interactionMCPStores[s.instanceID]; ok {
		return st
	}
	nowFn := time.Now
	if s.cfg.Interaction != nil && s.cfg.Interaction.Now != nil {
		nowFn = s.cfg.Interaction.Now
	}
	st := &interactionMCPBridgeStore{
		instanceID: s.instanceID,
		nowFn:      nowFn,
		leases:     map[[32]byte]interactionMCPLeaseRecord{},
	}
	interactionMCPStores[s.instanceID] = st
	instID := s.instanceID
	context.AfterFunc(s.interactionCtx, func() {
		interactionMCPStoresMu.Lock()
		delete(interactionMCPStores, instID)
		interactionMCPStoresMu.Unlock()
	})
	return st
}

func (st *interactionMCPBridgeStore) now() time.Time {
	if st != nil && st.nowFn != nil {
		return st.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (st *interactionMCPBridgeStore) purgeExpiredLocked(now time.Time) {
	for k, v := range st.leases {
		if !now.Before(v.expiresAt) {
			delete(st.leases, k)
		}
	}
}

func (st *interactionMCPBridgeStore) evictLocked() {
	for len(st.leases) >= maxInteractionMCPLeases {
		var oldestKey [32]byte
		var oldest time.Time
		found := false
		for k, v := range st.leases {
			if !found || v.createdAt.Before(oldest) {
				oldestKey, oldest, found = k, v.createdAt, true
			}
		}
		if !found {
			break
		}
		delete(st.leases, oldestKey)
	}
}

func (st *interactionMCPBridgeStore) put(token string, rec interactionMCPLeaseRecord) {
	digest := sha256.Sum256([]byte(token))
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	st.purgeExpiredLocked(now)
	st.evictLocked()
	st.leases[digest] = rec
}

func (st *interactionMCPBridgeStore) lookup(token string) (interactionMCPLeaseRecord, time.Time, bool) {
	digest := sha256.Sum256([]byte(token))
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	rec, ok := st.leases[digest]
	if !ok {
		return interactionMCPLeaseRecord{}, now, false
	}
	if !now.Before(rec.expiresAt) {
		delete(st.leases, digest)
		return rec, now, true
	}
	return rec, now, true
}

func (st *interactionMCPBridgeStore) revoke(leaseID, goalID string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	st.purgeExpiredLocked(now)
	count := 0
	for k, rec := range st.leases {
		matchLease := leaseID != "" && rec.leaseID == leaseID
		matchGoal := goalID != "" && rec.goalID == goalID
		if (matchLease || matchGoal) && !rec.revoked {
			rec.revoked = true
			st.leases[k] = rec
			count++
		}
	}
	return count
}

type bridgeHTTPErr struct {
	status    int
	code      string
	message   string
	retryable bool
}

func (e *bridgeHTTPErr) Error() string { return e.code + ": " + e.message }

func validateBridgeID(raw, label string) (string, *bridgeHTTPErr) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", &bridgeHTTPErr{http.StatusBadRequest, "InvalidQuery", label + " 不能为空。", false}
	}
	if len(s) > 160 || s == "." || s == ".." || strings.Contains(s, "..") {
		return "", &bridgeHTTPErr{http.StatusBadRequest, "InvalidQuery", label + " 格式非法或超出长度上限。", false}
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return "", &bridgeHTTPErr{http.StatusBadRequest, "InvalidQuery", label + " 包含非法字符。", false}
		}
	}
	return s, nil
}

func normalizeBridgeDrivers(in []string) ([]string, *bridgeHTTPErr) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id, bErr := validateBridgeID(raw, "allowed_drivers")
		if bErr != nil {
			return nil, bErr
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// IssueInteractionMCPBridgeLease 由进程内受信宿主直接签发与原生凭据严格分离的受控动作桥接租约。
func (s *Service) IssueInteractionMCPBridgeLease(ctx context.Context, req interactionbridge.IssueLeaseRequest) (interactionbridge.IssueLeaseResponse, error) {
	out, bErr := s.issueInteractionMCPLease(ctx, req)
	if bErr != nil {
		return interactionbridge.IssueLeaseResponse{}, bErr
	}
	return out, nil
}

// RevokeInteractionMCPBridgeLease 立即撤销指定的受控动作桥接租约。
func (s *Service) RevokeInteractionMCPBridgeLease(leaseID string) bool {
	st := s.interactionMCPStore()
	if st == nil || strings.TrimSpace(leaseID) == "" {
		return false
	}
	return st.revoke(strings.TrimSpace(leaseID), "") > 0
}

// RevokeInteractionMCPBridgeGoal 立即撤销指定目标下的全部受控动作桥接租约。
func (s *Service) RevokeInteractionMCPBridgeGoal(goalID string) int {
	st := s.interactionMCPStore()
	if st == nil || strings.TrimSpace(goalID) == "" {
		return 0
	}
	return st.revoke("", strings.TrimSpace(goalID))
}

func (s *Service) issueInteractionMCPLease(_ context.Context, req interactionbridge.IssueLeaseRequest) (interactionbridge.IssueLeaseResponse, *bridgeHTTPErr) {
	st := s.interactionMCPStore()
	if st == nil {
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusConflict, "BackendChanged", "后台已关闭，无法签发桥接租约。", false}
	}
	if strings.TrimSpace(req.ExpectedBackendInstanceID) != s.instanceID {
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusConflict, "BackendChanged", "预期后台实例标识与当前运行实例不匹配。", false}
	}
	wsID := s.boardWorkspaceID()
	if strings.TrimSpace(req.WorkspaceID) != wsID {
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusForbidden, "AccessDenied", "请求工作空间与当前后台工作空间不匹配。", false}
	}
	if prob := s.guardBoardWritable(); prob != nil {
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusConflict, "AccessDenied", prob.Message, false}
	}
	goalID, bErr := validateBridgeID(req.GoalID, "goal_id")
	if bErr != nil {
		return interactionbridge.IssueLeaseResponse{}, bErr
	}
	goal, prob := s.lookupInteractionGoal(goalID)
	if prob != nil {
		if prob.Code == uiprotocol.CodeNotFound {
			return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusNotFound, "EvidenceUnavailable", "目标不存在。", false}
		}
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{statusFor(prob.Code), "DependencyUnavailable", prob.Message, prob.Retryable}
	}
	if goal.Status != goalbook.GoalActive {
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusForbidden, "AccessDenied", "当前目标未激活、已暂停或已取消，禁止签发受控动作桥接租约。", false}
	}
	if req.GoalRevision > 0 && goal.Revision != req.GoalRevision {
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusConflict, "RevisionConflict", "请求目标修订与最新活动目标修订不一致。", false}
	}

	var runID, stepID string
	if req.AllowPropose {
		runID, bErr = validateBridgeID(req.RunID, "run_id")
		if bErr != nil {
			return interactionbridge.IssueLeaseResponse{}, bErr
		}
		stepID, bErr = validateBridgeID(req.StepID, "step_id")
		if bErr != nil {
			return interactionbridge.IssueLeaseResponse{}, bErr
		}
	} else {
		if strings.TrimSpace(req.RunID) != "" {
			runID, bErr = validateBridgeID(req.RunID, "run_id")
			if bErr != nil {
				return interactionbridge.IssueLeaseResponse{}, bErr
			}
		}
		if strings.TrimSpace(req.StepID) != "" {
			stepID, bErr = validateBridgeID(req.StepID, "step_id")
			if bErr != nil {
				return interactionbridge.IssueLeaseResponse{}, bErr
			}
		}
	}

	clientID := defaultBridgeClientID
	if strings.TrimSpace(req.ClientID) != "" {
		clientID, bErr = validateBridgeID(req.ClientID, "client_id")
		if bErr != nil {
			return interactionbridge.IssueLeaseResponse{}, bErr
		}
	}
	allowedDrivers, bErr := normalizeBridgeDrivers(req.AllowedDrivers)
	if bErr != nil {
		return interactionbridge.IssueLeaseResponse{}, bErr
	}
	ttl := interactionbridge.DefaultLeaseTTL
	if req.TTLSeconds < 0 {
		return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusBadRequest, "InvalidQuery", "ttl_seconds 不能为负数。", false}
	}
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
		if ttl > interactionbridge.MaxLeaseTTL {
			return interactionbridge.IssueLeaseResponse{}, &bridgeHTTPErr{http.StatusBadRequest, "InvalidQuery", "ttl_seconds 超出允许的桥接租约有效期上限。", false}
		}
	}

	now := st.now()
	expiresAt := now.Add(ttl).UTC()
	leaseID := "imcp-" + randomHex(12)
	// 生成 32 字节高熵不透明桥接令牌，长度与格式与原生后台凭据（12..24 字节）天然隔离且再做防碰撞。
	token := "imcp_t_" + randomWebToken(32)
	for s.Authenticate(token) {
		token = "imcp_t_" + randomWebToken(32)
	}

	allowReceipt := req.AllowReceipt || req.AllowPropose
	subject := s.interactionSubject()
	rec := interactionMCPLeaseRecord{
		leaseID:        leaseID,
		instanceID:     s.instanceID,
		workspaceID:    wsID,
		goalID:         goal.ID,
		goalRevision:   goal.Revision,
		projectID:      wsID,
		subject:        subject,
		runID:          runID,
		stepID:         stepID,
		clientID:       clientID,
		allowPropose:   req.AllowPropose,
		allowReceipt:   allowReceipt,
		allowedDrivers: allowedDrivers,
		createdAt:      now,
		expiresAt:      expiresAt,
	}
	st.put(token, rec)

	return interactionbridge.IssueLeaseResponse{
		LeaseID:           rec.leaseID,
		Token:             token,
		BackendInstanceID: rec.instanceID,
		WorkspaceID:       rec.workspaceID,
		GoalID:            rec.goalID,
		GoalRevision:      rec.goalRevision,
		ProjectID:         rec.projectID,
		Subject:           rec.subject,
		RunID:             rec.runID,
		StepID:            rec.stepID,
		ClientID:          rec.clientID,
		AllowPropose:      rec.allowPropose,
		AllowReceipt:      rec.allowReceipt,
		AllowedDrivers:    slices.Clone(rec.allowedDrivers),
		ExpiresAt:         rec.expiresAt,
	}, nil
}

type interactionMCPHandler struct {
	s         *Service
	sem       chan struct{}
	exactHost string
}

// registerInteractionMCPRoutes 在本机回环 HTTP 服务上注册受控动作 MCP 窄桥接路由。
// 若 HandlerOptions.Address 非空但不是合法回环地址，则拒绝注册，保持失败关闭。
func (s *Service) registerInteractionMCPRoutes(mux *http.ServeMux, sem chan struct{}, opts HandlerOptions) {
	exactHost := ""
	if addr := strings.TrimSpace(opts.Address); addr != "" {
		endpoint, ok := parseWebEndpoint(addr, s.instanceID)
		if !ok {
			return
		}
		exactHost = endpoint.host
	}
	h := &interactionMCPHandler{
		s:         s,
		sem:       sem,
		exactHost: exactHost,
	}
	mux.HandleFunc(interactionbridge.PathIssue, h.handleIssue)
	mux.HandleFunc(interactionbridge.PathRevoke, h.handleRevoke)
	mux.HandleFunc(interactionbridge.PathContext, h.handleContext)
	mux.HandleFunc(interactionbridge.PathDrivers, h.handleDrivers)
	mux.HandleFunc(interactionbridge.PathPropose, h.handlePropose)
	mux.HandleFunc(interactionbridge.PathReceipt, h.handleReceipt)
}

func (h *interactionMCPHandler) setHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func (h *interactionMCPHandler) fail(w http.ResponseWriter, status int, code, msg string, retryable bool) {
	h.setHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(interactionbridge.ErrorResponse{
		Code:      code,
		Message:   msg,
		Retryable: retryable,
	})
}

func (h *interactionMCPHandler) failErr(w http.ResponseWriter, err *bridgeHTTPErr) {
	h.fail(w, err.status, err.code, err.message, err.retryable)
}

func (h *interactionMCPHandler) writeJSON(w http.ResponseWriter, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		h.fail(w, http.StatusInternalServerError, "DependencyUnavailable", "桥接结果序列化失败。", false)
		return
	}
	h.setHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (h *interactionMCPHandler) guardTransport(w http.ResponseWriter, r *http.Request) ([]byte, func(), bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.fail(w, http.StatusMethodNotAllowed, "InvalidQuery", "受控动作桥接接口只接受 POST。", false)
		return nil, nil, false
	}
	if r.URL.RawQuery != "" {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "受控动作桥接接口不接受 URL 查询参数。", false)
		return nil, nil, false
	}
	if h.exactHost != "" {
		if r.Host != h.exactHost {
			h.fail(w, http.StatusForbidden, "AccessDenied", "Host 必须精确匹配本机回环监听地址。", false)
			return nil, nil, false
		}
	} else if !loopbackHost(r.Host) {
		h.fail(w, http.StatusForbidden, "AccessDenied", "只接受本机回环主机名。", false)
		return nil, nil, false
	}
	if len(r.Header.Values("Origin")) != 0 {
		h.fail(w, http.StatusForbidden, "AccessDenied", "受控动作桥接接口拒绝携带 Origin 的浏览器请求。", false)
		return nil, nil, false
	}
	if len(r.Header.Values("Sec-Fetch-Site")) != 0 {
		h.fail(w, http.StatusForbidden, "AccessDenied", "受控动作桥接接口拒绝浏览器 Fetch 请求。", false)
		return nil, nil, false
	}
	if len(r.Header.Values("Cookie")) != 0 {
		h.fail(w, http.StatusForbidden, "AccessDenied", "受控动作桥接接口拒绝携带浏览器会话 Cookie 的请求。", false)
		return nil, nil, false
	}
	cts := r.Header.Values("Content-Type")
	if len(cts) != 1 {
		h.fail(w, http.StatusUnsupportedMediaType, "InvalidQuery", "Content-Type 必须为单一的 application/json。", false)
		return nil, nil, false
	}
	mediaType, _, err := mime.ParseMediaType(cts[0])
	if err != nil || mediaType != "application/json" {
		h.fail(w, http.StatusUnsupportedMediaType, "InvalidQuery", "Content-Type 必须为 application/json。", false)
		return nil, nil, false
	}
	select {
	case h.sem <- struct{}{}:
	default:
		h.fail(w, http.StatusTooManyRequests, "RateLimited", "并发请求已达上限，请稍后重试。", true)
		return nil, nil, false
	}
	release := func() { <-h.sem }
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(ReadTimeout))
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		release()
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "请求体不可读。", false)
		return nil, nil, false
	}
	if len(body) > MaxBodyBytes {
		release()
		h.fail(w, http.StatusRequestEntityTooLarge, "BudgetExceeded", "请求体超出输入上限。", false)
		return nil, nil, false
	}
	return body, release, true
}

func extractStrictBearer(r *http.Request) (string, bool) {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return "", false
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(vals[0], prefix) {
		return "", false
	}
	tok := strings.TrimPrefix(vals[0], prefix)
	if tok == "" || strings.TrimSpace(tok) != tok {
		return "", false
	}
	return tok, true
}

func (h *interactionMCPHandler) handleIssue(w http.ResponseWriter, r *http.Request) {
	body, release, ok := h.guardTransport(w, r)
	if !ok {
		return
	}
	defer release()

	tok, ok := extractStrictBearer(r)
	if !ok || !h.s.Authenticate(tok) {
		h.fail(w, http.StatusUnauthorized, "Unauthenticated", "签发桥接租约必须使用有效的原生后台 Bearer 凭据。", false)
		return
	}
	var req interactionbridge.IssueLeaseRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "签发桥接租约请求体不符合严格协议格式。", false)
		return
	}
	out, bErr := h.s.issueInteractionMCPLease(r.Context(), req)
	if bErr != nil {
		h.failErr(w, bErr)
		return
	}
	h.writeJSON(w, out)
}

func (h *interactionMCPHandler) handleRevoke(w http.ResponseWriter, r *http.Request) {
	body, release, ok := h.guardTransport(w, r)
	if !ok {
		return
	}
	defer release()

	tok, ok := extractStrictBearer(r)
	if !ok || !h.s.Authenticate(tok) {
		h.fail(w, http.StatusUnauthorized, "Unauthenticated", "撤销桥接租约必须使用有效的原生后台 Bearer 凭据。", false)
		return
	}
	var req interactionbridge.RevokeLeaseRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "撤销桥接租约请求体不符合严格协议格式。", false)
		return
	}
	if strings.TrimSpace(req.ExpectedBackendInstanceID) != h.s.instanceID {
		h.fail(w, http.StatusConflict, "BackendChanged", "预期后台实例标识与当前运行实例不匹配。", false)
		return
	}
	leaseID := strings.TrimSpace(req.LeaseID)
	goalID := strings.TrimSpace(req.GoalID)
	if leaseID == "" && goalID == "" {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "必须指定 lease_id 或 goal_id。", false)
		return
	}
	st := h.s.interactionMCPStore()
	if st == nil {
		h.fail(w, http.StatusConflict, "BackendChanged", "后台已关闭。", false)
		return
	}
	n := st.revoke(leaseID, goalID)
	h.writeJSON(w, interactionbridge.RevokeLeaseResponse{
		BackendInstanceID: h.s.instanceID,
		RevokedCount:      n,
	})
}

func (h *interactionMCPHandler) authenticateBridgeLease(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	scope interactionbridge.ScopeCheck,
) (interactionMCPLeaseRecord, interaction.GoalContext, bool) {
	st := h.s.interactionMCPStore()
	if st == nil {
		h.fail(w, http.StatusConflict, "BackendChanged", "后台已关闭，旧桥接绑定已失效。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	tok, ok := extractStrictBearer(r)
	if !ok {
		h.fail(w, http.StatusUnauthorized, "Unauthenticated", "缺少有效的受控动作桥接 Bearer 凭据。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	// 严格拒绝后台原生 UI 凭据直接访问模型侧桥接接口，强制凭据分离。
	if h.s.Authenticate(tok) {
		h.fail(w, http.StatusForbidden, "AccessDenied", "受控动作桥接接口拒绝使用原生后台凭据，请通过受信入口签发专用桥接租约。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	rec, now, found := st.lookup(tok)
	if !found {
		h.fail(w, http.StatusUnauthorized, "Unauthenticated", "受控动作桥接凭据无效或属于已更换的后台实例。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if rec.revoked {
		h.fail(w, http.StatusUnauthorized, "Unauthenticated", "受控动作桥接租约已被撤销。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if !now.Before(rec.expiresAt) {
		h.fail(w, http.StatusUnauthorized, "Unauthenticated", "受控动作桥接租约已过期。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if rec.instanceID != h.s.instanceID || strings.TrimSpace(scope.ExpectedBackendInstanceID) != h.s.instanceID {
		h.fail(w, http.StatusConflict, "BackendChanged", "后台实例已变更，旧受控动作桥接绑定已失效。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	wsID := h.s.boardWorkspaceID()
	if rec.workspaceID != wsID || strings.TrimSpace(scope.ExpectedWorkspaceID) != wsID {
		h.fail(w, http.StatusForbidden, "AccessDenied", "请求工作空间与当前后台工作空间不一致。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if strings.TrimSpace(scope.ExpectedGoalID) != rec.goalID {
		h.fail(w, http.StatusForbidden, "AccessDenied", "禁止跨目标使用受控动作桥接租约。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if scope.ExpectedGoalRevision == 0 || scope.ExpectedGoalRevision != rec.goalRevision {
		h.fail(w, http.StatusConflict, "RevisionConflict", "请求目标修订与桥接租约绑定修订不一致。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if prob := h.s.guardBoardWritable(); prob != nil {
		h.fail(w, http.StatusConflict, "AccessDenied", prob.Message, false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}

	live, err := (backendGoalContextProvider{svc: h.s}).GetGoalContext(ctx, rec.goalID)
	if err != nil {
		if errors.Is(err, goalbook.ErrNotFound) {
			h.fail(w, http.StatusNotFound, "EvidenceUnavailable", "绑定的目标已不存在。", false)
			return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
		}
		h.fail(w, http.StatusServiceUnavailable, "DependencyUnavailable", "无法核验服务端活动目标状态。", true)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if live.GoalID != rec.goalID || live.ProjectID != wsID || live.Subject != h.s.interactionSubject() {
		h.fail(w, http.StatusForbidden, "AccessDenied", "服务端活动目标归属与租约绑定不一致。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if live.Canceled || live.Paused || !live.Active {
		h.fail(w, http.StatusForbidden, "AccessDenied", "当前目标未激活、已暂停或已取消，已拒绝受控动作访问。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	if live.GoalRevision != strconv.FormatUint(rec.goalRevision, 10) {
		h.fail(w, http.StatusConflict, "RevisionConflict", "目标修订已变更，旧受控动作桥接租约已失效。", false)
		return interactionMCPLeaseRecord{}, interaction.GoalContext{}, false
	}
	return rec, live, true
}

func (h *interactionMCPHandler) handleContext(w http.ResponseWriter, r *http.Request) {
	body, release, ok := h.guardTransport(w, r)
	if !ok {
		return
	}
	defer release()

	var req interactionbridge.ContextRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "上下文核验请求体不符合严格协议格式。", false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deadlineInspect)
	defer cancel()
	rec, live, ok := h.authenticateBridgeLease(ctx, w, r, req.ScopeCheck)
	if !ok {
		return
	}
	h.writeJSON(w, interactionbridge.ContextResponse{
		BackendInstanceID: h.s.instanceID,
		WorkspaceID:       h.s.boardWorkspaceID(),
		LeaseID:           rec.leaseID,
		GoalID:            rec.goalID,
		GoalRevision:      rec.goalRevision,
		ProjectID:         rec.projectID,
		Subject:           rec.subject,
		RunID:             rec.runID,
		StepID:            rec.stepID,
		ClientID:          rec.clientID,
		AllowPropose:      rec.allowPropose,
		AllowReceipt:      rec.allowReceipt,
		AllowedDrivers:    slices.Clone(rec.allowedDrivers),
		ExpiresAt:         rec.expiresAt,
		GoalContext:       live,
	})
}

func (h *interactionMCPHandler) handleDrivers(w http.ResponseWriter, r *http.Request) {
	body, release, ok := h.guardTransport(w, r)
	if !ok {
		return
	}
	defer release()

	var req interactionbridge.DriversRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "驱动查询请求体不符合严格协议格式。", false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deadlineInspect)
	defer cancel()
	rec, _, ok := h.authenticateBridgeLease(ctx, w, r, req.ScopeCheck)
	if !ok {
		return
	}
	toolHost, err := h.s.ActionToolHost()
	if err != nil {
		h.fail(w, http.StatusConflict, "BackendChanged", "后台动作宿主已关闭。", false)
		return
	}
	all := toolHost.ListDrivers()
	drivers := make([]interaction.DriverStatus, 0, len(all))
	for _, st := range all {
		if len(rec.allowedDrivers) > 0 && !slices.Contains(rec.allowedDrivers, strings.TrimSpace(st.Descriptor.ID)) {
			continue
		}
		drivers = append(drivers, st)
	}
	h.writeJSON(w, interactionbridge.DriversResponse{
		BackendInstanceID: h.s.instanceID,
		WorkspaceID:       h.s.boardWorkspaceID(),
		Drivers:           drivers,
	})
}

func (h *interactionMCPHandler) handlePropose(w http.ResponseWriter, r *http.Request) {
	body, release, ok := h.guardTransport(w, r)
	if !ok {
		return
	}
	defer release()

	var req interactionbridge.ProposeRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "受控动作提案请求体不符合严格协议格式。", false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deadlineInspect)
	defer cancel()
	rec, _, ok := h.authenticateBridgeLease(ctx, w, r, req.ScopeCheck)
	if !ok {
		return
	}
	if !rec.allowPropose {
		h.fail(w, http.StatusForbidden, "AccessDenied", "当前受控动作桥接租约未授予提案资格。", false)
		return
	}
	if rec.runID == "" || rec.stepID == "" {
		h.fail(w, http.StatusForbidden, "AccessDenied", "当前受控动作桥接租约缺少受信 run/step 绑定，已拒绝提案。", false)
		return
	}
	driverID := strings.TrimSpace(req.DriverID)
	if len(rec.allowedDrivers) > 0 && !slices.Contains(rec.allowedDrivers, driverID) {
		h.fail(w, http.StatusForbidden, "AccessDenied", "请求驱动不在当前租约允许白名单内。", false)
		return
	}
	if req.TTLSeconds < 0 {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "ttl_seconds 不能为负数。", false)
		return
	}
	toolHost, err := h.s.ActionToolHost()
	if err != nil {
		h.fail(w, http.StatusConflict, "BackendChanged", "后台动作宿主已关闭。", false)
		return
	}
	proposal, err := toolHost.Propose(ctx, ActionToolCaller{ClientID: rec.clientID}, ActionToolProposeInput{
		GoalID:        rec.goalID,
		GoalRevision:  rec.goalRevision,
		RunID:         rec.runID,
		StepID:        rec.stepID,
		DriverID:      driverID,
		DriverVersion: strings.TrimSpace(req.DriverVersion),
		Target:        req.Target,
		Control:       req.Control,
		Action:        req.Action,
		Params:        req.Params,
		Expected:      req.Expected,
		TTL:           time.Duration(req.TTLSeconds) * time.Second,
	})
	if err != nil {
		h.failInteractionErr(w, err)
		return
	}
	// 纵深防御：确保向工具侧回传的提案对象不含任何输入明文。
	proposal.NormalizedParams.Text = ""
	proposal.NormalizedParams.Sensitive = false
	proposal.NormalizedParams.FullScreen = false
	h.writeJSON(w, interactionbridge.ProposeResponse{
		BackendInstanceID: h.s.instanceID,
		WorkspaceID:       h.s.boardWorkspaceID(),
		Proposal:          proposal,
	})
}

func (h *interactionMCPHandler) handleReceipt(w http.ResponseWriter, r *http.Request) {
	body, release, ok := h.guardTransport(w, r)
	if !ok {
		return
	}
	defer release()

	var req interactionbridge.ReceiptRequest
	if err := uiprotocol.DecodeStrict(body, &req); err != nil {
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "受控动作回执请求体不符合严格协议格式。", false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deadlineInspect)
	defer cancel()
	rec, _, ok := h.authenticateBridgeLease(ctx, w, r, req.ScopeCheck)
	if !ok {
		return
	}
	if !rec.allowPropose && !rec.allowReceipt {
		h.fail(w, http.StatusForbidden, "AccessDenied", "当前受控动作桥接租约未授予回执查询资格。", false)
		return
	}
	receiptID, bErr := validateBridgeID(req.ReceiptID, "receipt_id")
	if bErr != nil {
		h.failErr(w, bErr)
		return
	}
	toolHost, err := h.s.ActionToolHost()
	if err != nil {
		h.fail(w, http.StatusConflict, "BackendChanged", "后台动作宿主已关闭。", false)
		return
	}
	mr, err := toolHost.GetModelReceipt(ctx, ActionToolCaller{ClientID: rec.clientID}, rec.goalID, receiptID)
	if err != nil {
		h.failInteractionErr(w, err)
		return
	}
	if mr.GoalID != rec.goalID {
		h.fail(w, http.StatusForbidden, "AccessDenied", "禁止跨目标查询受控动作回执。", false)
		return
	}
	h.writeJSON(w, interactionbridge.ReceiptResponse{
		BackendInstanceID: h.s.instanceID,
		WorkspaceID:       h.s.boardWorkspaceID(),
		Receipt:           mr,
	})
}

func (h *interactionMCPHandler) failInteractionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, interaction.ErrInvalidInput), errors.Is(err, interaction.ErrCapabilityUnsupported),
		errors.Is(err, interaction.ErrDeliveryInvalid):
		h.fail(w, http.StatusBadRequest, "InvalidQuery", "受控动作请求参数不合法或驱动不支持该能力。", false)
	case errors.Is(err, interaction.ErrNotFound):
		h.fail(w, http.StatusNotFound, "EvidenceUnavailable", "目标提案或回执不存在。", false)
	case errors.Is(err, interaction.ErrDriverDisabled):
		h.fail(w, http.StatusForbidden, "DriverDisabled", "目标动作驱动已停用。", false)
	case errors.Is(err, interaction.ErrDriverUnavailable), errors.Is(err, interaction.ErrDriverDisconnected):
		h.fail(w, http.StatusServiceUnavailable, "DriverUnavailable", "目标动作驱动未登记或当前不可用。", true)
	case errors.Is(err, interaction.ErrDriverMismatch):
		h.fail(w, http.StatusConflict, "DriverMismatch", "驱动版本或运行实例已变化，请重新发现后再提交提案。", false)
	case errors.Is(err, interaction.ErrDeliveryVerificationMismatch):
		h.fail(w, http.StatusConflict, "InvalidState", "当前交付版本已出现外部核验不一致，已停止同授权后续动作；请由用户核对并明确新授权后再开启新一轮验证。", false)
	case errors.Is(err, interaction.ErrDeliveryWithdrawn), errors.Is(err, interaction.ErrDeliveryTampered):
		h.fail(w, http.StatusConflict, "InvalidState", "关联交付已撤回、失效或内容已被篡改，已阻止后续动作。", false)
	case errors.Is(err, interaction.ErrRevisionConflict), errors.Is(err, interaction.ErrContextDrifted),
		errors.Is(err, interaction.ErrProposalExpired), errors.Is(err, interaction.ErrAlreadyDecided),
		errors.Is(err, interaction.ErrDeliveryStale):
		h.fail(w, http.StatusConflict, "RevisionConflict", "目标修订、上下文或提案状态已变化。", false)
	case errors.Is(err, interaction.ErrUntrustedCaller), errors.Is(err, interaction.ErrForbidden),
		errors.Is(err, interaction.ErrScopeDenied), errors.Is(err, interaction.ErrTargetOutOfScope),
		errors.Is(err, interaction.ErrCrossGoal), errors.Is(err, interaction.ErrSensitiveTargetRejected),
		errors.Is(err, interaction.ErrCredentialLeakBlocked), errors.Is(err, interaction.ErrGrantRevoked),
		errors.Is(err, interaction.ErrGrantExpired), errors.Is(err, interaction.ErrPermissionRevoked),
		errors.Is(err, interaction.ErrGoalStopped), errors.Is(err, interaction.ErrProposalRejected),
		errors.Is(err, interaction.ErrProposalCanceled), errors.Is(err, interaction.ErrPracticeWindowRequired):
		h.fail(w, http.StatusForbidden, "AccessDenied", "请求违反受控动作安全边界，已拒绝。", false)
	case errors.Is(err, interaction.ErrClosed):
		h.fail(w, http.StatusConflict, "BackendChanged", "后台动作引擎已关闭。", false)
	default:
		h.fail(w, http.StatusServiceUnavailable, "DependencyUnavailable", "受控动作引擎暂时不可用。", true)
	}
}
