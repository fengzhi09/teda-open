package l2config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	maxCandidateLabelRunes = 64
	maxDefaultModelBytes   = 128
)

// McodeExecutionCandidate 描述经宿主配置校验通过、可直接用于 L2 隔离委派的一个
// mcode custom_provider 模型候选。仅包含非秘密身份元数据，严禁携带凭据或配置原文。
type McodeExecutionCandidate struct {
	Provider        string `json:"provider"`
	ProviderLabel   string `json:"provider_label,omitempty"`
	Model           string `json:"model"`
	ModelLabel      string `json:"model_label,omitempty"`
	ModelRef        string `json:"model_ref"`
	Destination     string `json:"destination"`
	CredentialStamp string `json:"credential_stamp"`
	MatchesDefault  bool   `json:"matches_default"`
}

// McodeExecutionChoiceCatalog 是首次无既有 TEDA 执行偏好、且当前 mcode 默认模型
// 不能直接隔离委派时的受校验候选快照。
type McodeExecutionChoiceCatalog struct {
	DefaultModel string                    `json:"default_model,omitempty"`
	DefaultName  string                    `json:"default_name,omitempty"`
	ConfigDigest string                    `json:"config_digest"`
	Candidates   []McodeExecutionCandidate `json:"candidates"`
}

// McodeExecutionChoiceRequest 描述人工明确选定的首次 mcode 执行模型及防过期校验条件。
type McodeExecutionChoiceRequest struct {
	Provider                string
	Model                   string
	ExpectedCredentialStamp string
	ExpectedConfigDigest    string
}

type mcodeExecutionPreferenceFile struct {
	Mcode mcodeExecutionPreferenceEntry `json:"mcode"`
}

type mcodeExecutionPreferenceEntry struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// ListMcodeExecutionCandidates 只读检查当前用户尚无 TEDA 执行偏好且 mcode 当前默认模型
// 不能直接隔离委派时，返回本机 ~/.minimax/config.yaml 中全部通过校验的 custom_provider
// 模型候选（按当前默认模型同名优先、再按渠道与模型稳定排序）。
//
// 若用户已有合法偏好，返回 execution_preference_already_set；
// 若偏好文件损坏或不可读，原样返回对应 SourceError；
// 若当前 defaultModel 已指向受支持的 custom_provider，返回 default_model_already_custom。
func ListMcodeExecutionCandidates() (McodeExecutionChoiceCatalog, error) {
	home, _ := os.UserHomeDir()
	return listMcodeExecutionCandidatesWithHome(home)
}

func listMcodeExecutionCandidatesWithHome(home string) (McodeExecutionChoiceCatalog, error) {
	pref, err := readMcodeExecutionPreference()
	if err != nil {
		return McodeExecutionChoiceCatalog{}, err
	}
	if pref != nil {
		return McodeExecutionChoiceCatalog{}, sourceErr("execution_preference_already_set")
	}

	b := newBrokerWithHome(home)
	doc, err := readMcodeHostDoc(b)
	if err != nil {
		return McodeExecutionChoiceCatalog{}, err
	}

	rawDefault, _ := doc["defaultModel"].(string)
	rawDefault = strings.TrimSpace(rawDefault)
	if rawDefault != "" {
		if _, err := parseMcodeDefaultModel(rawDefault); err == nil {
			return McodeExecutionChoiceCatalog{}, sourceErr("default_model_already_custom")
		}
	}

	defaultModel, defaultName := extractSafeMcodeDefaultName(rawDefault)

	type rankedCandidate struct {
		cand McodeExecutionCandidate
		rank int
	}
	var ranked []rankedCandidate

	providers, _ := doc["custom_provider"].(map[string]any)
	for _, providerName := range sortedKeys(providers) {
		if !refPattern.MatchString(providerName) {
			continue
		}
		pv, _ := providers[providerName].(map[string]any)
		if pv == nil {
			continue
		}
		if enabled, ok := pv["enabled"].(bool); ok && !enabled {
			continue
		}
		models, _ := pv["models"].(map[string]any)
		if len(models) == 0 {
			continue
		}
		providerLabel := sanitizeCandidateLabel(stringField(pv["name"]), providerName)

		for _, modelName := range sortedKeys(models) {
			if modelName == "" || strings.TrimSpace(modelName) != modelName || hasControlChars(modelName) {
				continue
			}
			parsed := parsedMcodeDefaultModel{
				provider: providerName,
				model:    modelName,
			}
			prof, destination, err := resolveMcodeCustomProviderProfile(b, doc, parsed)
			if err != nil {
				continue
			}
			metaMap, _ := models[modelName].(map[string]any)
			modelLabel := sanitizeCandidateLabel(stringField(metaMap["name"]), modelName)
			matchRank := matchMcodeDefaultModelRank(modelName, defaultModel, defaultName)
			ranked = append(ranked, rankedCandidate{
				cand: McodeExecutionCandidate{
					Provider:        prof.Provider,
					ProviderLabel:   providerLabel,
					Model:           prof.Model,
					ModelLabel:      modelLabel,
					ModelRef:        prof.ModelRef,
					Destination:     destination,
					CredentialStamp: prof.CredentialStamp,
					MatchesDefault:  matchRank < 2,
				},
				rank: matchRank,
			})
		}
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].rank != ranked[j].rank {
			return ranked[i].rank < ranked[j].rank
		}
		if ranked[i].cand.Provider != ranked[j].cand.Provider {
			return ranked[i].cand.Provider < ranked[j].cand.Provider
		}
		return ranked[i].cand.Model < ranked[j].cand.Model
	})

	candidates := make([]McodeExecutionCandidate, len(ranked))
	for i := range ranked {
		candidates[i] = ranked[i].cand
	}

	catalog := McodeExecutionChoiceCatalog{
		DefaultModel: defaultModel,
		DefaultName:  defaultName,
		Candidates:   candidates,
	}
	catalog.ConfigDigest = computeMcodeChoiceCatalogDigest(catalog)
	return catalog, nil
}

// SaveInitialMcodeExecutionPreference 仅在人工明确选择首次 mcode 执行模型后，
// 核验当前尚无既有偏好、真实配置与候选快照未过期、目标路径安全，随后原子排他落盘用户私有的
// os.UserConfigDir()/teda/execution.json（0600），绝不覆盖已有偏好，也不修改 mcode 配置。
func SaveInitialMcodeExecutionPreference(req McodeExecutionChoiceRequest) (ProfileConfig, error) {
	home, _ := os.UserHomeDir()
	return saveInitialMcodeExecutionPreferenceWithHome(home, req)
}

func saveInitialMcodeExecutionPreferenceWithHome(home string, req McodeExecutionChoiceRequest) (ProfileConfig, error) {
	provider := strings.TrimSpace(req.Provider)
	model := strings.TrimSpace(req.Model)
	expectedStamp := strings.TrimSpace(req.ExpectedCredentialStamp)
	expectedDigest := strings.TrimSpace(req.ExpectedConfigDigest)

	if provider == "" || provider != req.Provider || !refPattern.MatchString(provider) ||
		model == "" || model != req.Model || hasControlChars(model) ||
		expectedStamp == "" {
		return ProfileConfig{}, sourceErr("execution_choice_invalid")
	}

	catalog, err := listMcodeExecutionCandidatesWithHome(home)
	if err != nil {
		return ProfileConfig{}, err
	}
	if expectedDigest != "" && catalog.ConfigDigest != expectedDigest {
		return ProfileConfig{}, sourceErr("execution_choice_stale")
	}

	var matched *McodeExecutionCandidate
	for i := range catalog.Candidates {
		c := &catalog.Candidates[i]
		if c.Provider == provider && c.Model == model {
			matched = c
			break
		}
	}
	if matched == nil || matched.CredentialStamp != expectedStamp {
		return ProfileConfig{}, sourceErr("execution_choice_stale")
	}

	payload, err := json.MarshalIndent(mcodeExecutionPreferenceFile{
		Mcode: mcodeExecutionPreferenceEntry{
			Provider: provider,
			Model:    model,
		},
	}, "", "  ")
	if err != nil {
		return ProfileConfig{}, sourceErr("execution_choice_invalid")
	}
	payload = append(payload, '\n')
	if _, err := parseExecutionPreferenceJSON(payload); err != nil {
		return ProfileConfig{}, err
	}

	tedaDir, prefPath, err := ensureSafeExecutionPrefTarget()
	if err != nil {
		return ProfileConfig{}, err
	}
	if err := writeExclusivePrivateFile(tedaDir, prefPath, payload); err != nil {
		return ProfileConfig{}, err
	}

	prof, err := resolveHostAgentProfile(home, AgentMcode)
	if err != nil {
		return ProfileConfig{}, err
	}
	if prof.Provider != provider || prof.Model != model || prof.CredentialStamp != expectedStamp {
		return ProfileConfig{}, sourceErr("execution_choice_stale")
	}
	return prof, nil
}

func ensureSafeExecutionPrefTarget() (tedaDir string, prefPath string, err error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && !filepath.IsAbs(xdg) {
		return "", "", sourceErr("execution_preference_path_unsafe")
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" || !filepath.IsAbs(cfgDir) {
		return "", "", sourceErr("execution_preference_path_unsafe")
	}
	cfgDir = filepath.Clean(cfgDir)

	if err := ensureSafePrivateDir(cfgDir, false); err != nil {
		return "", "", err
	}

	tedaDir = filepath.Join(cfgDir, executionPrefDirName)
	if err := ensureSafePrivateDir(tedaDir, true); err != nil {
		return "", "", err
	}

	prefPath = filepath.Join(tedaDir, executionPrefFileName)
	info, err := os.Lstat(prefPath)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", "", sourceErr("execution_preference_path_unsafe")
		}
		return "", "", sourceErr("execution_preference_already_set")
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", "", sourceErr("execution_preference_path_unsafe")
	}
	return tedaDir, prefPath, nil
}

// ensureSafePrivateDir 校验或创建安全目录：拒绝符号链接、非目录、非当前用户所有或全局可写目录。
// 当 createPrivate 为 true 且目录不存在时按 0700 创建。
func ensureSafePrivateDir(dir string, createPrivate bool) error {
	info, err := os.Lstat(dir)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() ||
			!isOwnedByCurrentUser(info) || info.Mode().Perm()&0o002 != 0 {
			return sourceErr("execution_preference_path_unsafe")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return sourceErr("execution_preference_path_unsafe")
	}

	// 若目录不存在，先向上核实最近已存在祖先目录并非符号链接，再逐级安全创建。
	missing := []string{dir}
	cur := filepath.Dir(dir)
	for cur != "" && cur != missing[len(missing)-1] {
		st, statErr := os.Lstat(cur)
		if statErr == nil {
			if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
				return sourceErr("execution_preference_path_unsafe")
			}
			break
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return sourceErr("execution_preference_path_unsafe")
		}
		missing = append(missing, cur)
		cur = filepath.Dir(cur)
	}

	for i := len(missing) - 1; i >= 0; i-- {
		part := missing[i]
		if mkErr := os.Mkdir(part, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return sourceErr("execution_preference_path_unsafe")
		}
		st, statErr := os.Lstat(part)
		if statErr != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() ||
			!isOwnedByCurrentUser(st) || st.Mode().Perm()&0o002 != 0 {
			return sourceErr("execution_preference_path_unsafe")
		}
		if createPrivate && part == dir && st.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(part, 0o700)
		}
	}
	return nil
}

func extractSafeMcodeDefaultName(raw string) (defaultModel string, shortName string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxDefaultModelBytes || hasControlChars(raw) || looksSensitiveLabel(raw) {
		return "", ""
	}
	defaultModel = raw
	if idx := strings.LastIndexByte(raw, '/'); idx >= 0 && idx+1 < len(raw) {
		shortName = strings.TrimSpace(raw[idx+1:])
	} else {
		shortName = raw
	}
	return defaultModel, shortName
}

func matchMcodeDefaultModelRank(model, defaultModel, defaultShortName string) int {
	if defaultShortName == "" && defaultModel == "" {
		return 2
	}
	if defaultShortName != "" && model == defaultShortName {
		return 0
	}
	if defaultModel != "" && model == defaultModel {
		return 0
	}
	if defaultShortName != "" && strings.EqualFold(model, defaultShortName) {
		return 1
	}
	if defaultModel != "" && strings.EqualFold(model, defaultModel) {
		return 1
	}
	return 2
}

func computeMcodeChoiceCatalogDigest(c McodeExecutionChoiceCatalog) string {
	raw, err := json.Marshal(struct {
		DefaultModel string                    `json:"default_model,omitempty"`
		Candidates   []McodeExecutionCandidate `json:"candidates"`
	}{
		DefaultModel: c.DefaultModel,
		Candidates:   c.Candidates,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append([]byte("mcode-choice|"), raw...))
	return "mc-" + hex.EncodeToString(sum[:16])
}

func stringField(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func sanitizeCandidateLabel(raw, key string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == key || hasControlChars(raw) || utf8.RuneCountInString(raw) > maxCandidateLabelRunes {
		return ""
	}
	if looksSensitiveLabel(raw) {
		return ""
	}
	return raw
}

func looksSensitiveLabel(s string) bool {
	lower := strings.ToLower(s)
	if strings.Contains(s, "://") || strings.Contains(s, "${") || strings.Contains(s, "@") {
		return true
	}
	if strings.Contains(lower, "bearer ") || strings.Contains(lower, "sk-") ||
		strings.Contains(lower, "api_key") || strings.Contains(lower, "apikey") ||
		strings.Contains(lower, "secret") || strings.Contains(lower, "token") ||
		strings.Contains(lower, "password") {
		return true
	}
	return false
}
