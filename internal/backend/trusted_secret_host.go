package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

const (
	// TrustedSecretProtocolVersion 是本机受信凭据私有管道的固定协议版本。
	TrustedSecretProtocolVersion = 1

	// TrustedSecretTransportFD 使用部署者预先通过 socketpair 建立并传入的 AF_UNIX 文件描述符。
	TrustedSecretTransportFD = "fd"
	// TrustedSecretTransportSocket 连接部署者预先创建且仅当前用户可访问的 0600 本机 Unix 域套接字。
	TrustedSecretTransportSocket = "socket"

	maxTrustedSecretConfigBytes          = 16 << 10
	maxTrustedSecretFrameBytes           = 32 << 10
	maxTrustedSecretSocketPathBytes      = 104
	defaultTrustedSecretMaxTTLSeconds    = 300
	maxTrustedSecretTTLSeconds           = 3600
	defaultTrustedSecretDeliveryTimeout  = 5 * time.Second
	minTrustedSecretDeliveryTimeout      = 100 * time.Millisecond
	maxTrustedSecretDeliveryTimeout      = 30 * time.Second
	defaultTrustedSecretHandshakeTimeout = 5 * time.Second
	maxTrustedSecretConcurrentReqs       = 4
	maxTrustedSecretPromptRunes          = 512
	maxTrustedSecretPurposeRunes         = 256
	maxTrustedSecretServiceRunes         = 128
	maxTrustedSecretRefIDRunes           = 128
)

var trustedSecretIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

// TrustedSecretHostConfig 是本机受信凭据接收管道的显式启动配置。
// 必须由部署者在本地明确启用；HTTP、MCP、模型或网页会话均无权开启、修改或指定接收方。
type TrustedSecretHostConfig struct {
	SinkID           string
	ReceiverService  string
	Transport        string
	SocketPath       string
	FD               int
	// Conn 可选：仅供进程内直接传入已预先连接的本机 Unix 域流连接（仍执行内核对端身份校验与握手）。
	Conn             *net.UnixConn
	PeerPID          int
	AllowedKinds     []goalbook.SecretKind
	AllowedGoalIDs   []string
	MaxTTLSeconds    int
	DeliveryTimeout  time.Duration
	HandshakeTimeout time.Duration
}

type trustedSecretFileConfig struct {
	Version           int      `json:"version"`
	SinkID            string   `json:"sink_id"`
	ReceiverService   string   `json:"receiver_service"`
	Transport         string   `json:"transport"`
	SocketPath        string   `json:"socket_path,omitempty"`
	FD                int      `json:"fd,omitempty"`
	PeerPID           int      `json:"peer_pid,omitempty"`
	AllowedKinds      []string `json:"allowed_kinds,omitempty"`
	AllowedGoalIDs    []string `json:"allowed_goal_ids,omitempty"`
	MaxTTLSeconds     int      `json:"max_ttl_seconds,omitempty"`
	DeliveryTimeoutMS int      `json:"delivery_timeout_ms,omitempty"`
}

// TrustedSecretHello 是启动握手阶段由后台向本机受信凭据接收进程发送的首帧。
type TrustedSecretHello struct {
	Type              string   `json:"type"`
	Version           int      `json:"version"`
	BackendInstanceID string   `json:"backend_instance_id"`
	SinkID            string   `json:"sink_id"`
	ReceiverService   string   `json:"receiver_service"`
	AllowedKinds      []string `json:"allowed_kinds"`
	MaxTTLSeconds     int      `json:"max_ttl_seconds"`
}

// TrustedSecretHelloAck 是本机受信凭据接收进程对握手的确认帧，必须精确匹配固定 sink_id 与 receiver_service。
type TrustedSecretHelloAck struct {
	Type            string `json:"type"`
	Version         int    `json:"version"`
	OK              bool   `json:"ok"`
	SinkID          string `json:"sink_id"`
	ReceiverService string `json:"receiver_service"`
	Error           string `json:"error,omitempty"`
}

// TrustedSecretAskRequest 是本机受信凭据接收进程为已存在目标申请一次性密码或 auth-key 的请求帧。
type TrustedSecretAskRequest struct {
	Type             string `json:"type"`
	ID               string `json:"id"`
	CommandID        string `json:"command_id,omitempty"`
	GoalID           string `json:"goal_id"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty"`
	QuestionID       string `json:"question_id,omitempty"`
	Kind             string `json:"kind"`
	Prompt           string `json:"prompt"`
	Purpose          string `json:"purpose"`
	TTLSeconds       int    `json:"ttl_seconds"`
	SinkID           string `json:"sink_id,omitempty"`
	ReceiverService  string `json:"receiver_service,omitempty"`
}

// TrustedSecretAskResponse 是后台对 ask_secret 请求的脱敏结果帧（不含任何密钥值）。
type TrustedSecretAskResponse struct {
	Type             string     `json:"type"`
	ID               string     `json:"id"`
	OK               bool       `json:"ok"`
	GoalID           string     `json:"goal_id,omitempty"`
	GoalRevision     uint64     `json:"goal_revision,omitempty"`
	QuestionID       string     `json:"question_id,omitempty"`
	QuestionRevision uint64     `json:"question_revision,omitempty"`
	Replayed         bool       `json:"replayed,omitempty"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	ErrorCode        string     `json:"error_code,omitempty"`
	Error            string     `json:"error,omitempty"`
}

// TrustedSecretStatusRequest 是本机受信凭据接收进程只读核对己方待答状态的请求帧。
type TrustedSecretStatusRequest struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	GoalID     string `json:"goal_id"`
	QuestionID string `json:"question_id"`
}

// TrustedSecretStatusResponse 是只读状态核对响应帧，绝不含任何明文凭据。
type TrustedSecretStatusResponse struct {
	Type          string `json:"type"`
	ID            string `json:"id"`
	OK            bool   `json:"ok"`
	GoalID        string `json:"goal_id,omitempty"`
	QuestionID    string `json:"question_id,omitempty"`
	Status        string `json:"status,omitempty"`
	SecretOutcome string `json:"secret_outcome,omitempty"`
	SecretRef     string `json:"secret_ref,omitempty"`
	DeliveryState string `json:"delivery_state,omitempty"`
	DeliveryID    string `json:"delivery_id,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`
	Error         string `json:"error,omitempty"`
}

// TrustedSecretConfirmRequest 是本机受信凭据接收进程在核对自身接收记录后，
// 安全结束未确认交付（uncertain）的协议请求帧；UI 无权调用本动作。
type TrustedSecretConfirmRequest struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	CommandID  string `json:"command_id,omitempty"`
	GoalID     string `json:"goal_id"`
	QuestionID string `json:"question_id"`
	DeliveryID string `json:"delivery_id"`
	Received   bool   `json:"received"`
	RefID      string `json:"ref_id,omitempty"`
}

// TrustedSecretConfirmResponse 是后台对 confirm_delivery 请求的脱敏结果帧。
type TrustedSecretConfirmResponse struct {
	Type          string `json:"type"`
	ID            string `json:"id"`
	OK            bool   `json:"ok"`
	GoalID        string `json:"goal_id,omitempty"`
	GoalRevision  uint64 `json:"goal_revision,omitempty"`
	QuestionID    string `json:"question_id,omitempty"`
	DeliveryID    string `json:"delivery_id,omitempty"`
	Status        string `json:"status,omitempty"`
	SecretOutcome string `json:"secret_outcome,omitempty"`
	SecretRef     string `json:"secret_ref,omitempty"`
	DeliveryState string `json:"delivery_state,omitempty"`
	Replayed      bool   `json:"replayed,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`
	Error         string `json:"error,omitempty"`
}

// TrustedSecretDeliverMessage 是后台通过本机私有管道向固定受信接收进程交付一次性凭据的帧。
// SecretValue 仅在内存发送后立即清零缓冲，绝不落盘、记日志、进队列或回显。
type TrustedSecretDeliverMessage struct {
	Type            string     `json:"type"`
	DeliveryID      string     `json:"delivery_id"`
	GoalID          string     `json:"goal_id"`
	TopicID         string     `json:"topic_id"`
	QuestionID      string     `json:"question_id"`
	GoalRevision    uint64     `json:"goal_revision"`
	RequestID       string     `json:"request_id,omitempty"`
	SinkID          string     `json:"sink_id"`
	ReceiverService string     `json:"receiver_service"`
	Kind            string     `json:"kind"`
	Purpose         string     `json:"purpose"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	SecretValue     string     `json:"secret_value"`
}

// TrustedSecretDeliverAck 是受信接收进程消费凭据后返回的非敏感回执帧。
type TrustedSecretDeliverAck struct {
	Type       string `json:"type"`
	DeliveryID string `json:"delivery_id"`
	OK         bool   `json:"ok"`
	RefID      string `json:"ref_id,omitempty"`
	Error      string `json:"error,omitempty"`
}

type trustedSecretFrameHeader struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

type secretDeliveryState string

const (
	secretDeliveryInFlight  secretDeliveryState = "in_flight"
	secretDeliveryDelivered secretDeliveryState = "delivered"
	secretDeliveryUncertain secretDeliveryState = "uncertain"
)

// LoadTrustedSecretHostConfig 从本地 0600 JSON 配置文件加载并严格校验受信凭据宿主管道配置。
// 拒绝符号链接、宽松权限、非当前用户文件、未知字段以及动态地址；绝不读取任何用户凭据或执行外部命令。
func LoadTrustedSecretHostConfig(path string, fdOverride int) (*TrustedSecretHostConfig, error) {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		return nil, errors.New("受信凭据宿主配置文件路径不能为空")
	}
	fi, err := os.Lstat(cleanPath)
	if err != nil {
		return nil, errors.New("无法访问受信凭据宿主配置文件")
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, errors.New("受信凭据宿主配置文件必须是普通文件且禁止符号链接")
	}
	if fi.Size() <= 0 || fi.Size() > maxTrustedSecretConfigBytes {
		return nil, errors.New("受信凭据宿主配置文件大小不合法")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("受信凭据宿主配置文件权限必须仅限当前用户（0600 或更严格）")
	}
	if err := validateTrustedSecretOwner(fi); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		return nil, errors.New("读取受信凭据宿主配置文件失败")
	}
	var fc trustedSecretFileConfig
	if err := decodeStrictTrustedJSON(raw, &fc); err != nil {
		return nil, errors.New("受信凭据宿主配置文件 JSON 结构或字段不合法")
	}
	if fc.Version != TrustedSecretProtocolVersion {
		return nil, errors.New("受信凭据宿主配置 version 必须为 1")
	}
	transport := strings.ToLower(strings.TrimSpace(fc.Transport))
	fd := fc.FD
	if fdOverride != 0 {
		if fdOverride < 3 {
			return nil, errors.New("--trusted-secret-fd 必须是 >= 3 的已连接文件描述符")
		}
		if transport != "" && transport != TrustedSecretTransportFD {
			return nil, errors.New("--trusted-secret-fd 不能与 socket 传输配置同时使用")
		}
		transport = TrustedSecretTransportFD
		fd = fdOverride
	}
	var kinds []goalbook.SecretKind
	for _, k := range fc.AllowedKinds {
		kinds = append(kinds, goalbook.SecretKind(strings.TrimSpace(k)))
	}
	var deliveryTimeout time.Duration
	if fc.DeliveryTimeoutMS < 0 {
		return nil, errors.New("delivery_timeout_ms 不能为负")
	}
	if fc.DeliveryTimeoutMS > 0 {
		deliveryTimeout = time.Duration(fc.DeliveryTimeoutMS) * time.Millisecond
	}
	cfg := &TrustedSecretHostConfig{
		SinkID:          fc.SinkID,
		ReceiverService: fc.ReceiverService,
		Transport:       transport,
		SocketPath:      fc.SocketPath,
		FD:              fd,
		PeerPID:         fc.PeerPID,
		AllowedKinds:    kinds,
		AllowedGoalIDs:  fc.AllowedGoalIDs,
		MaxTTLSeconds:   fc.MaxTTLSeconds,
		DeliveryTimeout: deliveryTimeout,
	}
	norm, err := normalizeTrustedSecretHostConfig(*cfg)
	if err != nil {
		return nil, err
	}
	return &norm, nil
}

func normalizeTrustedSecretHostConfig(cfg TrustedSecretHostConfig) (TrustedSecretHostConfig, error) {
	cfg.SinkID = strings.TrimSpace(cfg.SinkID)
	if !trustedSecretIDPattern.MatchString(cfg.SinkID) {
		return TrustedSecretHostConfig{}, errors.New("受信凭据配置 sink_id 不合法")
	}
	cfg.ReceiverService = strings.TrimSpace(cfg.ReceiverService)
	if !validTrustedSecretText(cfg.ReceiverService, 1, maxTrustedSecretServiceRunes) {
		return TrustedSecretHostConfig{}, errors.New("受信凭据配置 receiver_service 不合法")
	}
	if cfg.PeerPID < 0 {
		return TrustedSecretHostConfig{}, errors.New("受信凭据配置 peer_pid 不能为负")
	}

	if cfg.MaxTTLSeconds == 0 {
		cfg.MaxTTLSeconds = defaultTrustedSecretMaxTTLSeconds
	}
	if cfg.MaxTTLSeconds < 1 || cfg.MaxTTLSeconds > maxTrustedSecretTTLSeconds {
		return TrustedSecretHostConfig{}, errors.New("受信凭据配置 max_ttl_seconds 必须在 1 到 3600 秒之间")
	}

	if cfg.DeliveryTimeout == 0 {
		cfg.DeliveryTimeout = defaultTrustedSecretDeliveryTimeout
	}
	if cfg.DeliveryTimeout < minTrustedSecretDeliveryTimeout || cfg.DeliveryTimeout > maxTrustedSecretDeliveryTimeout {
		return TrustedSecretHostConfig{}, errors.New("受信凭据配置 delivery_timeout 必须在 100ms 到 30s 之间")
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = defaultTrustedSecretHandshakeTimeout
	}
	if cfg.HandshakeTimeout < minTrustedSecretDeliveryTimeout || cfg.HandshakeTimeout > maxTrustedSecretDeliveryTimeout {
		return TrustedSecretHostConfig{}, errors.New("受信凭据配置 handshake_timeout 必须在 100ms 到 30s 之间")
	}

	if len(cfg.AllowedKinds) == 0 {
		cfg.AllowedKinds = []goalbook.SecretKind{goalbook.SecretPasswd, goalbook.SecretAuthKey}
	} else {
		var dedup []goalbook.SecretKind
		for _, k := range cfg.AllowedKinds {
			k = goalbook.SecretKind(strings.TrimSpace(string(k)))
			if k != goalbook.SecretPasswd && k != goalbook.SecretAuthKey {
				return TrustedSecretHostConfig{}, errors.New("受信凭据配置 allowed_kinds 仅允许 passwd 或 auth-key")
			}
			if !slices.Contains(dedup, k) {
				dedup = append(dedup, k)
			}
		}
		cfg.AllowedKinds = dedup
	}

	if len(cfg.AllowedGoalIDs) > 0 {
		var dedupGoals []string
		for _, gid := range cfg.AllowedGoalIDs {
			gid = strings.TrimSpace(gid)
			if !trustedSecretIDPattern.MatchString(gid) {
				return TrustedSecretHostConfig{}, errors.New("受信凭据配置 allowed_goal_ids 包含非法目标标识")
			}
			if !slices.Contains(dedupGoals, gid) {
				dedupGoals = append(dedupGoals, gid)
			}
		}
		cfg.AllowedGoalIDs = dedupGoals
	}

	cfg.Transport = strings.ToLower(strings.TrimSpace(cfg.Transport))
	cfg.SocketPath = strings.TrimSpace(cfg.SocketPath)
	if cfg.Conn != nil {
		if cfg.SocketPath != "" || cfg.FD != 0 {
			return TrustedSecretHostConfig{}, errors.New("受信凭据配置直接连接 Conn 不能与 socket_path 或 fd 同用")
		}
		if cfg.Transport == "" {
			cfg.Transport = TrustedSecretTransportFD
		}
		return cfg, nil
	}

	switch cfg.Transport {
	case TrustedSecretTransportFD:
		if cfg.SocketPath != "" {
			return TrustedSecretHostConfig{}, errors.New("受信凭据配置 transport=fd 时不能指定 socket_path")
		}
		if cfg.FD < 3 {
			return TrustedSecretHostConfig{}, errors.New("受信凭据配置 transport=fd 必须提供 >= 3 的文件描述符")
		}
	case TrustedSecretTransportSocket:
		if cfg.FD != 0 {
			return TrustedSecretHostConfig{}, errors.New("受信凭据配置 transport=socket 时不能指定 fd")
		}
		if err := validateTrustedSecretSocketPathFormat(cfg.SocketPath); err != nil {
			return TrustedSecretHostConfig{}, err
		}
	default:
		return TrustedSecretHostConfig{}, errors.New("受信凭据配置 transport 仅支持 fd 或 socket")
	}
	return cfg, nil
}

func validateTrustedSecretSocketPathFormat(raw string) error {
	if raw == "" || strings.ContainsRune(raw, 0) || !filepath.IsAbs(raw) {
		return errors.New("受信凭据私有套接字路径必须是绝对路径")
	}
	if filepath.Clean(raw) != raw {
		return errors.New("受信凭据私有套接字路径必须是规范化绝对路径，禁止包含 .. 或冗余分隔符")
	}
	if len(raw) > maxTrustedSecretSocketPathBytes {
		return errors.New("受信凭据私有套接字路径超过系统限制长度")
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return errors.New("受信凭据私有套接字路径不能包含控制字符")
		}
	}
	return nil
}

func dialVerifiedTrustedSecretSocket(socketPath string, timeout time.Duration) (*net.UnixConn, error) {
	if err := validateTrustedSecretSocketPathFormat(socketPath); err != nil {
		return nil, err
	}
	parent := filepath.Dir(socketPath)
	pfi, err := os.Lstat(parent)
	if err != nil {
		return nil, errors.New("受信凭据私有套接字所在目录不可访问")
	}
	if pfi.Mode()&os.ModeSymlink != 0 || !pfi.IsDir() {
		return nil, errors.New("受信凭据私有套接字父目录必须是普通目录且禁止符号链接")
	}
	if pfi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("受信凭据私有套接字父目录权限必须仅限当前用户（0700 或更严格）")
	}
	if err := validateTrustedSecretOwner(pfi); err != nil {
		return nil, err
	}

	sfi, err := os.Lstat(socketPath)
	if err != nil {
		return nil, errors.New("受信凭据私有套接字不存在或不可访问")
	}
	if sfi.Mode()&os.ModeSymlink != 0 || sfi.Mode()&os.ModeSocket == 0 {
		return nil, errors.New("受信凭据私有路径必须是本机 Unix 域套接字且禁止符号链接")
	}
	if sfi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("受信凭据私有套接字权限必须仅限当前用户（0600 或更严格）")
	}
	if err := validateTrustedSecretOwner(sfi); err != nil {
		return nil, err
	}

	conn, err := net.DialTimeout("unix", socketPath, timeout)
	if err != nil {
		return nil, errors.New("无法连接预先建立的本机受信凭据接收管道")
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("本机受信凭据连接不是 Unix 域流连接")
	}
	return uc, nil
}

type trustedSecretHost struct {
	svc        *Service
	cfg        TrustedSecretHostConfig
	allowedMap map[goalbook.SecretKind]bool
	goalAllow  map[string]bool

	conn    *net.UnixConn
	writeMu sync.Mutex

	mu            sync.Mutex
	connected     bool
	closed        bool
	pendingAck    map[string]chan TrustedSecretDeliverAck
	questionState map[string]secretDeliveryState

	reqSem chan struct{}
	wg     sync.WaitGroup
}

func startTrustedSecretHost(svc *Service, rawCfg TrustedSecretHostConfig) (*trustedSecretHost, error) {
	cfg, err := normalizeTrustedSecretHostConfig(rawCfg)
	if err != nil {
		return nil, err
	}
	var conn *net.UnixConn
	switch {
	case cfg.Conn != nil:
		conn = cfg.Conn
	case cfg.Transport == TrustedSecretTransportFD:
		conn, err = validateAndAdoptTrustedSecretFD(cfg.FD)
		if err != nil {
			return nil, err
		}
	case cfg.Transport == TrustedSecretTransportSocket:
		conn, err = dialVerifiedTrustedSecretSocket(cfg.SocketPath, cfg.HandshakeTimeout)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("不支持的受信凭据管道传输方式")
	}

	if _, _, err := verifyTrustedSecretPeer(conn, cfg.PeerPID); err != nil {
		_ = conn.Close()
		return nil, err
	}

	allowedMap := make(map[goalbook.SecretKind]bool, len(cfg.AllowedKinds))
	allowedStrs := make([]string, 0, len(cfg.AllowedKinds))
	for _, k := range cfg.AllowedKinds {
		allowedMap[k] = true
		allowedStrs = append(allowedStrs, string(k))
	}
	var goalAllow map[string]bool
	if len(cfg.AllowedGoalIDs) > 0 {
		goalAllow = make(map[string]bool, len(cfg.AllowedGoalIDs))
		for _, gid := range cfg.AllowedGoalIDs {
			goalAllow[gid] = true
		}
	}

	h := &trustedSecretHost{
		svc:           svc,
		cfg:           cfg,
		allowedMap:    allowedMap,
		goalAllow:     goalAllow,
		conn:          conn,
		connected:     true,
		pendingAck:    map[string]chan TrustedSecretDeliverAck{},
		questionState: map[string]secretDeliveryState{},
		reqSem:        make(chan struct{}, maxTrustedSecretConcurrentReqs),
	}

	br := bufio.NewReaderSize(conn, maxTrustedSecretFrameBytes+1)
	if err := h.performHandshake(br, allowedStrs); err != nil {
		_ = conn.Close()
		return nil, err
	}

	// 仅在内核身份核验与协议握手全部通过后，向 Board 登记受信凭据回调。
	if err := svc.RegisterBoardSecretSink(cfg.SinkID, h.deliver); err != nil {
		_ = conn.Close()
		return nil, errors.New("登记本机受信凭据回调失败")
	}

	h.wg.Add(1)
	go h.readLoop(br)
	if svc.logger != nil {
		svc.logger.Info("本机受信凭据宿主管道已连接并完成握手",
			"receiver_service", cfg.ReceiverService,
			"transport", cfg.Transport,
			"max_ttl_seconds", cfg.MaxTTLSeconds,
		)
	}
	return h, nil
}

func (h *trustedSecretHost) performHandshake(br *bufio.Reader, allowedKinds []string) error {
	deadline := time.Now().Add(h.cfg.HandshakeTimeout)
	if err := h.conn.SetDeadline(deadline); err != nil {
		return errors.New("设置受信凭据握手截止时间失败")
	}
	defer func() {
		_ = h.conn.SetDeadline(time.Time{})
	}()

	hello := TrustedSecretHello{
		Type:              "hello",
		Version:           TrustedSecretProtocolVersion,
		BackendInstanceID: h.svc.InstanceID(),
		SinkID:            h.cfg.SinkID,
		ReceiverService:   h.cfg.ReceiverService,
		AllowedKinds:      allowedKinds,
		MaxTTLSeconds:     h.cfg.MaxTTLSeconds,
	}
	if _, err := h.writeFrame(hello, h.cfg.HandshakeTimeout, false); err != nil {
		return errors.New("发送受信凭据握手消息失败")
	}
	line, err := readBoundedLine(br)
	if err != nil {
		return errors.New("读取受信凭据握手确认失败")
	}
	var ack TrustedSecretHelloAck
	if err := decodeStrictTrustedJSON(line, &ack); err != nil {
		return errors.New("受信凭据握手确认格式不合法")
	}
	if ack.Type != "hello_ack" || ack.Version != TrustedSecretProtocolVersion || !ack.OK {
		return errors.New("受信凭据接收进程拒绝握手")
	}
	if strings.TrimSpace(ack.SinkID) != h.cfg.SinkID || strings.TrimSpace(ack.ReceiverService) != h.cfg.ReceiverService {
		return errors.New("受信凭据接收进程标识与启动配置不匹配")
	}
	return nil
}

func (h *trustedSecretHost) capabilities() *uiprotocol.BoardTrustedSecretHostCapabilities {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	connected := h.connected && !h.closed
	h.mu.Unlock()
	kinds := make([]string, 0, len(h.cfg.AllowedKinds))
	for _, k := range h.cfg.AllowedKinds {
		kinds = append(kinds, string(k))
	}
	return &uiprotocol.BoardTrustedSecretHostCapabilities{
		Enabled:         true,
		Connected:       connected,
		ReceiverService: h.cfg.ReceiverService,
		AllowedKinds:    kinds,
		MaxTTLSeconds:   h.cfg.MaxTTLSeconds,
	}
}

func (h *trustedSecretHost) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.connected = false
	for id, ch := range h.pendingAck {
		close(ch)
		delete(h.pendingAck, id)
	}
	conn := h.conn
	h.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	h.wg.Wait()
	h.svc.unregisterBoardSecretSink(h.cfg.SinkID)
}

func (h *trustedSecretHost) abortConnection() {
	h.mu.Lock()
	h.connected = false
	for id, ch := range h.pendingAck {
		close(ch)
		delete(h.pendingAck, id)
	}
	conn := h.conn
	h.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (h *trustedSecretHost) readLoop(br *bufio.Reader) {
	defer h.wg.Done()
	defer h.abortConnection()

	for {
		line, err := readBoundedLine(br)
		if err != nil {
			if !h.isClosed() && h.svc.logger != nil {
				h.svc.logger.Info("本机受信凭据宿主管道已断开",
					"receiver_service", h.cfg.ReceiverService,
				)
			}
			return
		}
		if len(line) == 0 {
			continue
		}
		var hdr trustedSecretFrameHeader
		if err := json.Unmarshal(line, &hdr); err != nil {
			clear(line)
			return
		}
		switch hdr.Type {
		case "deliver_secret_ack":
			var ack TrustedSecretDeliverAck
			err := decodeStrictTrustedJSON(line, &ack)
			clear(line)
			if err != nil {
				return
			}
			h.resolveDeliverAck(ack)

		case "ask_secret", "get_status", "confirm_delivery":
			frame := append([]byte(nil), line...)
			clear(line)
			select {
			case h.reqSem <- struct{}{}:
				h.wg.Add(1)
				go func(kind string, raw []byte) {
					defer h.wg.Done()
					defer func() { <-h.reqSem }()
					defer clear(raw)
					switch kind {
					case "ask_secret":
						h.handleAskSecret(raw)
					case "get_status":
						h.handleGetStatus(raw)
					case "confirm_delivery":
						h.handleConfirmDelivery(raw)
					}
				}(hdr.Type, frame)
			default:
				clear(frame)
				h.writeRequestRejected(hdr.Type, hdr.ID, uiprotocol.CodeRateLimited, "受信凭据通道并发请求已达上限。")
			}

		default:
			clear(line)
			return
		}
	}
}

func (h *trustedSecretHost) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *trustedSecretHost) resolveDeliverAck(ack TrustedSecretDeliverAck) {
	id := strings.TrimSpace(ack.DeliveryID)
	if id == "" {
		return
	}
	h.mu.Lock()
	ch, ok := h.pendingAck[id]
	if ok {
		delete(h.pendingAck, id)
	}
	h.mu.Unlock()
	if ok {
		ch <- ack
		close(ch)
	}
}

func (h *trustedSecretHost) handleAskSecret(raw []byte) {
	var req TrustedSecretAskRequest
	if err := decodeStrictTrustedJSON(raw, &req); err != nil {
		h.writeAskError("", uiprotocol.CodeInvalidArgument, "ask_secret 请求格式不合法。")
		return
	}
	reqID := strings.TrimSpace(req.ID)
	if !validTrustedSecretText(reqID, 1, 96) {
		h.writeAskError("", uiprotocol.CodeInvalidArgument, "ask_secret 缺少合法的请求编号 id。")
		return
	}
	if req.SinkID != "" && strings.TrimSpace(req.SinkID) != h.cfg.SinkID {
		h.writeAskError(reqID, uiprotocol.CodeAccessDenied, "禁止指定或更改未在启动配置绑定的接收方标识。")
		return
	}
	if req.ReceiverService != "" && strings.TrimSpace(req.ReceiverService) != h.cfg.ReceiverService {
		h.writeAskError(reqID, uiprotocol.CodeAccessDenied, "禁止指定或更改未在启动配置绑定的接收服务名。")
		return
	}
	goalID := strings.TrimSpace(req.GoalID)
	if !trustedSecretIDPattern.MatchString(goalID) {
		h.writeAskError(reqID, uiprotocol.CodeInvalidArgument, "goal_id 不合法。")
		return
	}
	if len(h.goalAllow) > 0 && !h.goalAllow[goalID] {
		h.writeAskError(reqID, uiprotocol.CodeAccessDenied, "目标不在当前受信凭据配置允许的预信任目标列表中。")
		return
	}
	cmdID := strings.TrimSpace(req.CommandID)
	if cmdID != "" && !trustedSecretIDPattern.MatchString(cmdID) {
		h.writeAskError(reqID, uiprotocol.CodeInvalidArgument, "command_id 不合法。")
		return
	}
	qID := strings.TrimSpace(req.QuestionID)
	if qID != "" && !trustedSecretIDPattern.MatchString(qID) {
		h.writeAskError(reqID, uiprotocol.CodeInvalidArgument, "question_id 不合法。")
		return
	}
	kind := goalbook.SecretKind(strings.TrimSpace(req.Kind))
	if !h.allowedMap[kind] {
		h.writeAskError(reqID, uiprotocol.CodeAccessDenied, "凭据类型不在本地启用配置允许范围内。")
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if !validTrustedSecretText(prompt, 1, maxTrustedSecretPromptRunes) {
		h.writeAskError(reqID, uiprotocol.CodeInvalidArgument, "prompt 不合法或超出长度限制。")
		return
	}
	purpose := strings.TrimSpace(req.Purpose)
	if !validTrustedSecretText(purpose, 1, maxTrustedSecretPurposeRunes) {
		h.writeAskError(reqID, uiprotocol.CodeInvalidArgument, "purpose 不合法或超出长度限制。")
		return
	}
	if req.TTLSeconds <= 0 || req.TTLSeconds > h.cfg.MaxTTLSeconds {
		h.writeAskError(reqID, uiprotocol.CodeInvalidArgument, "ttl_seconds 超出本地配置允许的有效期范围。")
		return
	}

	g, rec, err := h.svc.AskBoardSecret(goalbook.AskInput{
		CommandMeta: goalbook.CommandMeta{
			CommandID:        cmdID,
			ExpectedRevision: req.ExpectedRevision,
		},
		GoalID:     goalID,
		QuestionID: qID,
		QuestionSpec: goalbook.QuestionSpec{
			Kind:      goalbook.QuestionSecret,
			RequestID: reqID,
			Prompt:    prompt,
			Purpose:   purpose,
			Secret: &goalbook.SecretSpec{
				Kind:            kind,
				SinkID:          h.cfg.SinkID,
				ReceiverService: h.cfg.ReceiverService,
				Purpose:         purpose,
				TTLSeconds:      req.TTLSeconds,
			},
		},
	})
	if err != nil {
		prob := boardProblem(err)
		h.writeAskError(reqID, prob.Code, prob.Message)
		return
	}
	resp := TrustedSecretAskResponse{
		Type:         "ask_secret_result",
		ID:           reqID,
		OK:           true,
		GoalID:       g.ID,
		GoalRevision: g.Revision,
		QuestionID:   rec.ResultID,
		Replayed:     rec.Replayed,
	}
	if g.PendingQuestion != nil && g.PendingQuestion.ID == rec.ResultID {
		resp.QuestionRevision = g.PendingQuestion.QuestionRevision
		resp.ExpiresAt = g.PendingQuestion.ExpiresAt
	} else {
		for i := len(g.QuestionHistory) - 1; i >= 0; i-- {
			if g.QuestionHistory[i].ID == rec.ResultID {
				resp.QuestionRevision = g.QuestionHistory[i].QuestionRevision
				resp.ExpiresAt = g.QuestionHistory[i].ExpiresAt
				break
			}
		}
	}
	_, _ = h.writeFrame(resp, h.cfg.DeliveryTimeout, false)
}

func (h *trustedSecretHost) handleGetStatus(raw []byte) {
	var req TrustedSecretStatusRequest
	if err := decodeStrictTrustedJSON(raw, &req); err != nil {
		h.writeStatusError("", uiprotocol.CodeInvalidArgument, "get_status 请求格式不合法。")
		return
	}
	reqID := strings.TrimSpace(req.ID)
	if !validTrustedSecretText(reqID, 1, 96) {
		h.writeStatusError("", uiprotocol.CodeInvalidArgument, "get_status 缺少合法的请求编号 id。")
		return
	}
	goalID := strings.TrimSpace(req.GoalID)
	questionID := strings.TrimSpace(req.QuestionID)
	if !trustedSecretIDPattern.MatchString(goalID) || !trustedSecretIDPattern.MatchString(questionID) {
		h.writeStatusError(reqID, uiprotocol.CodeInvalidArgument, "goal_id 或 question_id 不合法。")
		return
	}
	if len(h.goalAllow) > 0 && !h.goalAllow[goalID] {
		h.writeStatusError(reqID, uiprotocol.CodeAccessDenied, "目标不在当前受信凭据配置允许的预信任目标列表中。")
		return
	}
	st, prob := h.svc.openBoardStore()
	if prob != nil {
		h.writeStatusError(reqID, prob.Code, prob.Message)
		return
	}
	g, err := st.GetGoal(goalID)
	if err != nil {
		p := boardProblem(err)
		h.writeStatusError(reqID, p.Code, p.Message)
		return
	}
	q, ok := findOwnedSecretQuestion(g, questionID, h.cfg.SinkID)
	if !ok {
		h.writeStatusError(reqID, uiprotocol.CodeNotFound, "未找到归属当前接收方的凭据待答记录。")
		return
	}
	status := string(q.Status)
	if q.Status == goalbook.QuestionPending && q.ExpiresAt != nil && !st.Now().Before(*q.ExpiresAt) {
		status = string(goalbook.QuestionExpired)
	}
	resp := TrustedSecretStatusResponse{
		Type:       "status_result",
		ID:         reqID,
		OK:         true,
		GoalID:     g.ID,
		QuestionID: q.ID,
		Status:     status,
	}
	if q.Answer != nil {
		resp.SecretOutcome = string(q.Answer.SecretOutcome)
		resp.SecretRef = q.Answer.SecretRef
	}
	if q.SecretDelivery != nil {
		resp.DeliveryID = q.SecretDelivery.DeliveryID
		if q.SecretDelivery.State != "" {
			resp.DeliveryState = string(q.SecretDelivery.State)
		}
	}
	h.mu.Lock()
	if ds, ok := h.questionState[q.ID]; ok {
		if ds == secretDeliveryInFlight || resp.DeliveryState == "" {
			resp.DeliveryState = string(ds)
		}
	}
	h.mu.Unlock()
	_, _ = h.writeFrame(resp, h.cfg.DeliveryTimeout, false)
}

func (h *trustedSecretHost) handleConfirmDelivery(raw []byte) {
	var req TrustedSecretConfirmRequest
	if err := decodeStrictTrustedJSON(raw, &req); err != nil {
		h.writeConfirmError("", uiprotocol.CodeInvalidArgument, "confirm_delivery 请求格式不合法。")
		return
	}
	reqID := strings.TrimSpace(req.ID)
	if !validTrustedSecretText(reqID, 1, 96) {
		h.writeConfirmError("", uiprotocol.CodeInvalidArgument, "confirm_delivery 缺少合法的请求编号 id。")
		return
	}
	goalID := strings.TrimSpace(req.GoalID)
	questionID := strings.TrimSpace(req.QuestionID)
	deliveryID := strings.TrimSpace(req.DeliveryID)
	if !trustedSecretIDPattern.MatchString(goalID) || !trustedSecretIDPattern.MatchString(questionID) || !trustedSecretIDPattern.MatchString(deliveryID) {
		h.writeConfirmError(reqID, uiprotocol.CodeInvalidArgument, "goal_id、question_id 或 delivery_id 不合法。")
		return
	}
	cmdID := strings.TrimSpace(req.CommandID)
	if cmdID != "" && !trustedSecretIDPattern.MatchString(cmdID) {
		h.writeConfirmError(reqID, uiprotocol.CodeInvalidArgument, "command_id 不合法。")
		return
	}
	if len(h.goalAllow) > 0 && !h.goalAllow[goalID] {
		h.writeConfirmError(reqID, uiprotocol.CodeAccessDenied, "目标不在当前受信凭据配置允许的预信任目标列表中。")
		return
	}
	refID := strings.TrimSpace(req.RefID)
	if req.Received {
		if !validTrustedSecretText(refID, 1, maxTrustedSecretRefIDRunes) {
			h.writeConfirmError(reqID, uiprotocol.CodeInvalidArgument, "确认已接收凭据时必须提供合法且非空的 ref_id。")
			return
		}
	} else {
		refID = ""
	}

	g, rec, err := h.svc.ResolveBoardUncertainSecret(goalbook.ResolveUncertainSecretInput{
		CommandMeta: goalbook.CommandMeta{CommandID: cmdID},
		GoalID:      goalID,
		QuestionID:  questionID,
		DeliveryID:  deliveryID,
		SinkID:      h.cfg.SinkID,
		Received:    req.Received,
		RefID:       refID,
		TrustedHost: true,
	})
	if err != nil {
		if errors.Is(err, goalbook.ErrConflict) {
			h.writeConfirmError(reqID, uiprotocol.CodeConflict, "当前凭据问题没有匹配的未确认交付记录。")
			return
		}
		prob := boardProblem(err)
		h.writeConfirmError(reqID, prob.Code, prob.Message)
		return
	}

	h.mu.Lock()
	if req.Received {
		h.questionState[questionID] = secretDeliveryDelivered
	} else {
		delete(h.questionState, questionID)
	}
	h.mu.Unlock()

	resp := TrustedSecretConfirmResponse{
		Type:         "confirm_delivery_result",
		ID:           reqID,
		OK:           true,
		GoalID:       g.ID,
		GoalRevision: g.Revision,
		QuestionID:   questionID,
		DeliveryID:   deliveryID,
		Replayed:     rec.Replayed,
	}
	if q, ok := findOwnedSecretQuestion(g, questionID, h.cfg.SinkID); ok {
		resp.Status = string(q.Status)
		if q.Answer != nil {
			resp.SecretOutcome = string(q.Answer.SecretOutcome)
			resp.SecretRef = q.Answer.SecretRef
		}
		if q.SecretDelivery != nil {
			resp.DeliveryState = string(q.SecretDelivery.State)
		}
	}
	if h.svc.logger != nil {
		h.svc.logger.Info("本机受信凭据接收方已核实并安全结束未确认交付",
			"receiver_service", h.cfg.ReceiverService,
			"goal_id", g.ID,
			"question_id", questionID,
			"delivery_id", deliveryID,
			"received", req.Received,
		)
	}
	_, _ = h.writeFrame(resp, h.cfg.DeliveryTimeout, false)
}

func findOwnedSecretQuestion(g goalbook.Goal, questionID, sinkID string) (goalbook.Question, bool) {
	matches := func(q *goalbook.Question) bool {
		return q != nil && q.ID == questionID && q.Kind == goalbook.QuestionSecret && q.Secret != nil && q.Secret.SinkID == sinkID
	}
	if matches(g.PendingQuestion) {
		return *g.PendingQuestion, true
	}
	for i := len(g.QuestionHistory) - 1; i >= 0; i-- {
		q := g.QuestionHistory[i]
		if matches(&q) {
			return q, true
		}
	}
	return goalbook.Question{}, false
}

// deliver 是注册到 goalbook.Store 的生产 SecretSink 回调：
// 严格单次交付给预先连接的本机受信凭据接收进程并读取回执，绝不自动重发、不落盘、不记录明文日志。
func (h *trustedSecretHost) deliver(ctx context.Context, d goalbook.SecretDelivery) (goalbook.SecretSinkResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return goalbook.SecretSinkResult{}, goalbook.ErrSecretUnavailable
	}
	if d.Value == "" || d.QuestionID == "" || d.SinkID != h.cfg.SinkID || d.ReceiverService != h.cfg.ReceiverService || !h.allowedMap[d.Kind] {
		return goalbook.SecretSinkResult{}, goalbook.ErrSecretUnavailable
	}

	deliveryID := strings.TrimSpace(d.DeliveryID)
	if deliveryID == "" {
		deliveryID = "dlv_" + randomHex(8)
	}
	ackCh := make(chan TrustedSecretDeliverAck, 1)

	h.mu.Lock()
	if prev, exists := h.questionState[d.QuestionID]; exists {
		h.mu.Unlock()
		switch prev {
		case secretDeliveryUncertain, secretDeliveryInFlight, secretDeliveryDelivered:
			// 已发出过凭据或回执未确认：严格禁止自动重发。
			return goalbook.SecretSinkResult{}, goalbook.ErrSecretDeliveryUncertain
		}
	}
	if h.closed || !h.connected {
		h.mu.Unlock()
		return goalbook.SecretSinkResult{}, goalbook.ErrSecretUnavailable
	}
	if len(h.questionState) >= 4096 {
		h.pruneDeliveredStatesLocked()
	}
	h.questionState[d.QuestionID] = secretDeliveryInFlight
	h.pendingAck[deliveryID] = ackCh
	h.mu.Unlock()

	var exp *time.Time
	if !d.ExpiresAt.IsZero() {
		t := d.ExpiresAt.UTC()
		exp = &t
	}
	msg := TrustedSecretDeliverMessage{
		Type:            "deliver_secret",
		DeliveryID:      deliveryID,
		GoalID:          d.GoalID,
		TopicID:         d.TopicID,
		QuestionID:      d.QuestionID,
		GoalRevision:    d.GoalRevision,
		RequestID:       d.RequestID,
		SinkID:          h.cfg.SinkID,
		ReceiverService: h.cfg.ReceiverService,
		Kind:            string(d.Kind),
		Purpose:         d.Purpose,
		ExpiresAt:       exp,
		SecretValue:     d.Value,
	}

	timeout := h.cfg.DeliveryTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}

	written, err := h.writeFrame(msg, timeout, true)
	msg.SecretValue = ""
	if err != nil {
		if written > 0 {
			// 部分或全部明文字节已进入内核管道：标记未确认并断开连接，绝不重发。
			h.markDeliveryUncertain(d.QuestionID, deliveryID)
			h.abortConnection()
			return goalbook.SecretSinkResult{}, goalbook.ErrSecretDeliveryUncertain
		}
		h.clearDeliveryInFlight(d.QuestionID, deliveryID)
		h.abortConnection()
		return goalbook.SecretSinkResult{}, goalbook.ErrSecretUnavailable
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ack, ok := <-ackCh:
		if !ok {
			// 管道在收到回执前关闭（丢回执）：标记未确认，绝不重发。
			h.markDeliveryUncertain(d.QuestionID, deliveryID)
			return goalbook.SecretSinkResult{}, goalbook.ErrSecretDeliveryUncertain
		}
		if !ack.OK {
			// 对端明确协议拒绝：本回调绝不自动重发，绝不回显对端原始错误正文，返回明确拒绝错误以区分未交付/不确定。
			h.clearDeliveryInFlight(d.QuestionID, deliveryID)
			return goalbook.SecretSinkResult{}, goalbook.ErrSecretRejected
		}
		rawRef := strings.TrimSpace(ack.RefID)
		if rawRef == "" {
			// 对端宣称 ok 但缺回执引用：凭据已发出，标记未确认并断开连接，绝不重发。
			h.markDeliveryUncertain(d.QuestionID, deliveryID)
			h.abortConnection()
			return goalbook.SecretSinkResult{}, goalbook.ErrSecretDeliveryUncertain
		}
		h.markDeliveryDelivered(d.QuestionID, deliveryID)
		if h.svc.logger != nil {
			h.svc.logger.Info("本机受信凭据已完成一次性交付并读取回执",
				"receiver_service", h.cfg.ReceiverService,
				"goal_id", d.GoalID,
				"question_id", d.QuestionID,
				"delivery_id", deliveryID,
				"has_ref", true,
			)
		}
		// 绝不透传外部任意 ref_id，由 goalbook 按本地已绑定的 delivery_id 派生非敏感收讫引用。
		return goalbook.SecretSinkResult{}, nil

	case <-timer.C:
		h.markDeliveryUncertain(d.QuestionID, deliveryID)
		h.abortConnection()
		return goalbook.SecretSinkResult{}, goalbook.ErrSecretDeliveryUncertain

	case <-ctx.Done():
		h.markDeliveryUncertain(d.QuestionID, deliveryID)
		h.abortConnection()
		return goalbook.SecretSinkResult{}, goalbook.ErrSecretDeliveryUncertain
	}
}

func (h *trustedSecretHost) markDeliveryDelivered(questionID, deliveryID string) {
	h.mu.Lock()
	delete(h.pendingAck, deliveryID)
	h.questionState[questionID] = secretDeliveryDelivered
	h.mu.Unlock()
}

func (h *trustedSecretHost) markDeliveryUncertain(questionID, deliveryID string) {
	h.mu.Lock()
	delete(h.pendingAck, deliveryID)
	h.questionState[questionID] = secretDeliveryUncertain
	h.mu.Unlock()
}

func (h *trustedSecretHost) clearDeliveryInFlight(questionID, deliveryID string) {
	h.mu.Lock()
	delete(h.pendingAck, deliveryID)
	if h.questionState[questionID] == secretDeliveryInFlight {
		delete(h.questionState, questionID)
	}
	h.mu.Unlock()
}

func (h *trustedSecretHost) pruneDeliveredStatesLocked() {
	for qID, state := range h.questionState {
		if state == secretDeliveryDelivered {
			delete(h.questionState, qID)
		}
	}
	// 持久去重权威在 goalbook；若内存缓存仍超上限，清理非在途条目避免长跑进程内存缓慢增长。
	if len(h.questionState) >= 4096 {
		for qID, state := range h.questionState {
			if state != secretDeliveryInFlight {
				delete(h.questionState, qID)
			}
		}
	}
}

func (h *trustedSecretHost) writeAskError(reqID, code, msg string) {
	_, _ = h.writeFrame(TrustedSecretAskResponse{
		Type:      "ask_secret_result",
		ID:        reqID,
		OK:        false,
		ErrorCode: code,
		Error:     msg,
	}, h.cfg.DeliveryTimeout, false)
}

func (h *trustedSecretHost) writeStatusError(reqID, code, msg string) {
	_, _ = h.writeFrame(TrustedSecretStatusResponse{
		Type:      "status_result",
		ID:        reqID,
		OK:        false,
		ErrorCode: code,
		Error:     msg,
	}, h.cfg.DeliveryTimeout, false)
}

func (h *trustedSecretHost) writeConfirmError(reqID, code, msg string) {
	_, _ = h.writeFrame(TrustedSecretConfirmResponse{
		Type:      "confirm_delivery_result",
		ID:        reqID,
		OK:        false,
		ErrorCode: code,
		Error:     msg,
	}, h.cfg.DeliveryTimeout, false)
}

func (h *trustedSecretHost) writeRequestRejected(reqType, reqID, code, msg string) {
	switch reqType {
	case "ask_secret":
		h.writeAskError(reqID, code, msg)
	case "get_status":
		h.writeStatusError(reqID, code, msg)
	case "confirm_delivery":
		h.writeConfirmError(reqID, code, msg)
	}
}

func (h *trustedSecretHost) writeFrame(v any, timeout time.Duration, scrub bool) (int, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return 0, errors.New("序列化受信凭据帧失败")
	}
	raw = append(raw, '\n')
	if scrub {
		defer clear(raw)
	}
	if len(raw) > maxTrustedSecretFrameBytes {
		return 0, errors.New("受信凭据帧超过长度上限")
	}

	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	if h.conn == nil {
		return 0, errors.New("受信凭据连接未就绪")
	}
	if timeout > 0 {
		_ = h.conn.SetWriteDeadline(time.Now().Add(timeout))
		defer func() { _ = h.conn.SetWriteDeadline(time.Time{}) }()
	}
	total := 0
	for total < len(raw) {
		n, werr := h.conn.Write(raw[total:])
		total += n
		if werr != nil {
			return total, errors.New("写入受信凭据管道失败")
		}
	}
	return total, nil
}

func readBoundedLine(br *bufio.Reader) ([]byte, error) {
	line, err := br.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, errors.New("受信凭据帧超过最大字节数")
		}
		if errors.Is(err, io.EOF) && len(line) > 0 {
			// 拒绝未以换行符结束的截断帧。
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	out := append([]byte(nil), line...)
	out = bytes.TrimRight(out, "\r\n")
	return out, nil
}

func decodeStrictTrustedJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("trailing json content")
	}
	return nil
}

func validTrustedSecretText(s string, minRunes, maxRunes int) bool {
	n := utf8.RuneCountInString(s)
	if n < minRunes || n > maxRunes {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
