package interactionbridge

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"teda/internal/privatepath"
	"teda/internal/resourceapi"
)

// ReadPrivateRegularFile 严格校验并读取仅当前用户可访问（0600 或更严）的普通文件：
// 拒绝符号链接、非普通文件、组/其他用户权限位、非当前用户所有、超大文件以及 Lstat/Open 竞争替换。
func ReadPrivateRegularFile(filePath string, maxBytes int64, label string) ([]byte, error) {
	if strings.TrimSpace(filePath) == "" {
		return nil, resourceapi.NewProblem("AccessDenied", label+"路径为空。")
	}
	if maxBytes <= 0 {
		maxBytes = maxPrivateFileBytes
	}
	linfo, err := os.Lstat(filePath)
	if err != nil {
		return nil, resourceapi.NewProblem("AccessDenied", label+"不存在、不可读或已失效。")
	}
	if linfo.Mode()&fs.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, resourceapi.NewProblem("AccessDenied", label+"必须是普通文件，禁止使用符号链接或特殊文件。")
	}
	if !privatepath.Owned(filePath, linfo) {
		return nil, resourceapi.NewProblem("AccessDenied", label+"所有者不符或权限过宽，要求仅当前用户可访问（0600）。")
	}
	if linfo.Size() > maxBytes {
		return nil, resourceapi.NewProblem("AccessDenied", label+"超出安全体积上限。")
	}

	f, err := os.Open(filePath)
	if err != nil {
		return nil, resourceapi.NewProblem("AccessDenied", "无法打开"+label+"。")
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil || !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() ||
		!privatepath.PrivateFile(f) || finfo.Size() > maxBytes {
		return nil, resourceapi.NewProblem("AccessDenied", label+"在校验期间发生变化或不满足安全权限要求。")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, resourceapi.NewProblem("AccessDenied", "读取"+label+"失败。")
	}
	if int64(len(raw)) > maxBytes {
		return nil, resourceapi.NewProblem("AccessDenied", label+"超出安全体积上限。")
	}
	return raw, nil
}

// WritePrivateJSONFile 以 0600 权限原子写入严格限权的 JSON 文件。
func WritePrivateJSONFile(filePath string, value any) error {
	clean := strings.TrimSpace(filePath)
	if clean == "" {
		return resourceapi.NewProblem("InvalidQuery", "目标文件路径不能为空。")
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return resourceapi.NewProblem("DependencyUnavailable", "JSON 序列化失败。")
	}
	dir := filepath.Dir(clean)
	tmp, err := os.CreateTemp(dir, ".teda-priv-*.tmp")
	if err != nil {
		return resourceapi.NewProblem("DependencyUnavailable", "无法创建临时私有文件。")
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil || !privatepath.PrivateFile(tmp) {
		_ = tmp.Close()
		return resourceapi.NewProblem("DependencyUnavailable", "无法设置私有文件 0600 权限。")
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return resourceapi.NewProblem("DependencyUnavailable", "写入临时私有文件失败。")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return resourceapi.NewProblem("DependencyUnavailable", "落盘同步临时私有文件失败。")
	}
	if err := tmp.Close(); err != nil {
		return resourceapi.NewProblem("DependencyUnavailable", "关闭临时私有文件失败。")
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return resourceapi.NewProblem("DependencyUnavailable", "无法确认私有文件 0600 权限。")
	}
	if err := os.Rename(tmpPath, clean); err != nil {
		return resourceapi.NewProblem("DependencyUnavailable", "原子替换私有文件失败。")
	}
	ok = true
	return nil
}

// ReadNativeConnectionFile 只读加载由受信启动器持有的 0600 后台连接文件（l2config.Connection 契约）。
func ReadNativeConnectionFile(filePath string) (NativeConnection, error) {
	raw, err := ReadPrivateRegularFile(filePath, maxPrivateFileBytes, "本机后台连接文件")
	if err != nil {
		return NativeConnection{}, err
	}
	var nc NativeConnection
	if err := resourceapi.StrictDecodeJSON(raw, &nc); err != nil {
		return NativeConnection{}, resourceapi.NewProblem("AccessDenied", "本机后台连接文件格式非法或存在多余字段。")
	}
	if _, err := ValidateLoopbackURL(nc.URL); err != nil {
		return NativeConnection{}, err
	}
	if len(strings.TrimSpace(nc.Token)) < 12 || len(nc.Token) > 24 {
		return NativeConnection{}, resourceapi.NewProblem("AccessDenied", "本机后台连接文件凭据长度不合法。")
	}
	if strings.TrimSpace(nc.BackendInstanceID) == "" {
		return NativeConnection{}, resourceapi.NewProblem("AccessDenied", "本机后台连接文件缺少 backend_instance_id。")
	}
	return nc, nil
}

// ReadConnectionFile 只读加载由受信启动器维护的 0600 受控动作桥接连接文件，并执行基础结构校验。
func ReadConnectionFile(filePath string) (ConnectionFile, error) {
	raw, err := ReadPrivateRegularFile(filePath, maxPrivateFileBytes, "受控动作桥接连接文件")
	if err != nil {
		return ConnectionFile{}, err
	}
	var cf ConnectionFile
	if err := resourceapi.StrictDecodeJSON(raw, &cf); err != nil {
		return ConnectionFile{}, resourceapi.NewProblem("AccessDenied", "受控动作桥接连接文件格式非法或存在多余字段。")
	}
	if err := ValidateConnectionFile(cf); err != nil {
		return ConnectionFile{}, err
	}
	return cf, nil
}

// WriteConnectionFile 以 0600 原子写入受控动作桥接连接文件。
func WriteConnectionFile(filePath string, cf ConnectionFile) error {
	if err := ValidateConnectionFile(cf); err != nil {
		return err
	}
	return WritePrivateJSONFile(filePath, cf)
}
