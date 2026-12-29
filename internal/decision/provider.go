package decision

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"teda/internal/interactionbridge"
)

type modelProvider string

const (
	providerValen = "valen"
	valenRevision = "dc9d3924ae3f129264b89ee6ce18ec30c8defb73"
	modelValen    = "Valen-Team/Valen-Decision-1.5-0.8B@" + valenRevision

	decisionConfigName = "decision.json"
	maxConfigBytes     = 4096
)

func IsLocalGeneralModel(provider, model string) bool {
	return provider == providerValen && model == modelValen
}

func IsLocalGeneralModelID(model string) bool {
	return model == modelValen
}

func loadModelProvider() (modelProvider, error) {
	dir, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%w: invalid decision configuration directory", ErrUnavailable)
	}
	dir = filepath.Join(dir, "teda")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return providerValen, nil
	}
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: invalid decision configuration directory", ErrUnavailable)
	}

	path := filepath.Join(dir, decisionConfigName)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return providerValen, nil
	} else if err != nil {
		return "", fmt.Errorf("%w: could not read decision.json", ErrUnavailable)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%w: invalid decision configuration directory", ErrUnavailable)
	}
	raw, err := interactionbridge.ReadPrivateRegularFile(path, maxConfigBytes, decisionConfigName)
	if err != nil {
		return "", fmt.Errorf("%w: could not read private decision.json", ErrUnavailable)
	}
	return parseModelProvider(raw)
}

func parseModelProvider(raw []byte) (modelProvider, error) {
	badConfig := fmt.Errorf("%w: invalid decision.json provider", ErrUnavailable)
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return "", badConfig
	}
	if key, err := dec.Token(); err != nil || key != "provider" {
		return "", badConfig
	}
	var provider modelProvider
	if err := dec.Decode(&provider); err != nil || provider != providerValen {
		return "", badConfig
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return "", badConfig
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", badConfig
	}
	return provider, nil
}
