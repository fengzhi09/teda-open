package main

import (
	"errors"
	"strings"

	"teda/internal/backend"
)

// prepareBackendTrustedSecretConfig 按本地显式启动参数加载本机受信凭据私有管道配置。
// 缺省完全关闭；单文件只读检查模式（--allow-file）禁止启用；绝不读取用户凭据、不改写原生配置、不执行外部命令。
func prepareBackendTrustedSecretConfig(cfg *backend.Config, configPath string, fd int, allowFiles []string) error {
	if cfg == nil {
		return errors.New("后台配置为空")
	}
	trimmedPath := strings.TrimSpace(configPath)
	if trimmedPath == "" && fd == 0 {
		return nil
	}
	if len(allowFiles) > 0 {
		return errors.New("单文件只读检查模式（--allow-file）禁止启用受信凭据宿主管道")
	}
	if trimmedPath == "" {
		return errors.New("--trusted-secret-fd 必须与 --trusted-secret-config 同用")
	}
	if fd < 0 || (fd > 0 && fd < 3) {
		return errors.New("--trusted-secret-fd 必须是 >= 3 的已连接本机管道文件描述符")
	}
	tsCfg, err := backend.LoadTrustedSecretHostConfig(trimmedPath, fd)
	if err != nil {
		return err
	}
	cfg.TrustedSecret = tsCfg
	return nil
}
