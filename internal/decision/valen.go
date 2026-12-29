package decision

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

//go:embed valen.py
var valenScript string

const (
	valenPythonBin      = "/usr/bin/python3"
	valenReadTimeout    = 15 * time.Second
	valenRequestTimeout = 75 * time.Second
	valenQueueLimit     = 3
)

func valenPaths() (sitePackages, modelDir string, err error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", "", fmt.Errorf("%w: invalid Valen home directory", ErrUnavailable)
	}
	localDir := filepath.Join(home, ".local")
	return filepath.Join(localDir, "lib", "python3.12", "site-packages"),
		filepath.Join(localDir, "share", "teda", "valen", valenRevision), nil
}

func valenEnv(workDir string) []string {
	return append(minimalEnv(workDir),
		"HOME="+workDir,
		"XDG_CONFIG_HOME="+filepath.Join(workDir, "config"),
		"XDG_CACHE_HOME="+filepath.Join(workDir, "cache"),
		"XDG_DATA_HOME="+filepath.Join(workDir, "share"),
		"HF_HOME="+filepath.Join(workDir, "huggingface"),
		"HF_HUB_OFFLINE=1",
		"HF_HUB_DISABLE_TELEMETRY=1",
		"HF_DATASETS_OFFLINE=1",
		"TRANSFORMERS_OFFLINE=1",
		"TOKENIZERS_PARALLELISM=false",
		"CUDA_VISIBLE_DEVICES=0",
	)
}

func rejectValenResponse(code string, hasAnswers bool) (map[string]Answer, bool, error) {
	if !hasAnswers {
		switch code {
		case "invalid_json", "invalid_input", "context_length_exceeded":
			return nil, false, fmt.Errorf("%w: Valen %s", ErrInvalid, code)
		case "checkpoint_unavailable", "unsafe_checkpoint", "runtime_unavailable":
			return nil, true, fmt.Errorf("%w: Valen %s", ErrUnavailable, code)
		case "inference_failed":
			return nil, false, fmt.Errorf("%w: Valen %s", ErrUnavailable, code)
		}
	}
	return nil, true, fmt.Errorf("%w: invalid Valen response", ErrUnavailable)
}
