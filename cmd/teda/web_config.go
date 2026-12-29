package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"teda/internal/interactionbridge"
	"teda/internal/privatepath"
)

const webBoxLiteRegistrationEnv = "TEDA_BOXLITE_REGISTRATION"

type webHostConfig struct {
	port                int
	boxLiteRegistration string
}

func loadWebHostConfig() (webHostConfig, error) {
	var cfg webHostConfig
	root, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(root) {
		return cfg, errors.New("无法定位用户的 TEDA 网页配置目录")
	}
	dir := filepath.Join(root, "teda")
	if info, err := os.Lstat(dir); err == nil && (!info.IsDir() || !privatepath.NoSharedWrite(dir, info)) {
		return cfg, errors.New("TEDA 网页配置目录必须是真实目录，且只能由当前用户更新")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, errors.New("无法检查用户的 TEDA 网页配置目录")
	}
	path := filepath.Join(dir, "web.json")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		raw, err := interactionbridge.ReadPrivateRegularFile(path, 8<<10, "用户 TEDA 网页配置 web.json")
		if err != nil {
			return cfg, err
		}
		cfg, err = decodeWebHostConfig(raw)
		if err != nil {
			return cfg, err
		}
	}
	if explicit := os.Getenv(webBoxLiteRegistrationEnv); explicit != "" {
		cfg.boxLiteRegistration = explicit
	}
	if cfg.boxLiteRegistration != "" {
		if !validWebRegistrationPath(cfg.boxLiteRegistration) {
			return cfg, errors.New("BoxLite 登记必须使用绝对文件路径")
		}
		if _, err := interactionbridge.ReadPrivateRegularFile(cfg.boxLiteRegistration, 1<<20, "BoxLite 登记"); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

func decodeWebHostConfig(raw []byte) (webHostConfig, error) {
	var cfg webHostConfig
	invalid := errors.New("web.json 必须是仅含 port 和 boxlite_registration 的 JSON 对象，字段不得重复")
	if !utf8.Valid(raw) {
		return cfg, invalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return cfg, invalid
	}
	seen := make(map[string]bool, 2)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return cfg, invalid
		}
		seen[name] = true
		switch name {
		case "port":
			if dec.Decode(&cfg.port) != nil || !validWebPort(cfg.port) {
				return cfg, errors.New("web.json 的 port 必须是 1 到 65535 的整数")
			}
		case "boxlite_registration":
			if dec.Decode(&cfg.boxLiteRegistration) != nil || !validWebRegistrationPath(cfg.boxLiteRegistration) {
				return cfg, errors.New("web.json 的 boxlite_registration 必须是绝对文件路径")
			}
		default:
			return cfg, invalid
		}
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') || dec.Decode(new(any)) != io.EOF {
		return cfg, invalid
	}
	return cfg, nil
}

func validWebPort(port int) bool { return port > 0 && port <= 65535 }

func validWebRegistrationPath(path string) bool {
	return filepath.IsAbs(path) && strings.TrimSpace(path) == path && !strings.ContainsAny(path, "\x00\r\n")
}
