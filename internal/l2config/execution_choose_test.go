package l2config

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func assertSourceKind(t *testing.T, err error, wantKind string) {
	t.Helper()
	var se *SourceError
	if err == nil || !errors.As(err, &se) || se.Kind != wantKind {
		t.Fatalf("期望 SourceError(%q)，实际得到：%v", wantKind, err)
	}
}

func TestMcodeExecutionChooseRejectsStaleConfigAndOptionChanges(t *testing.T) {
	home, _ := isolatedEnv(t)

	const yamlV1 = `defaultModel: minimax/MiniMax-M4
custom_provider:
  zai-max:
    enabled: true
    api: anthropic-messages
    options:
      baseURL: https://zai-v1.example.invalid/v1
      apiKey: synth-key-1
    models:
      MiniMax-M4:
        reasoning: true
      glm-5.4:
        reasoning: false
`
	writeSyntheticHomeFile(t, home, ".minimax/config.yaml", yamlV1)
	catV1, err := ListMcodeExecutionCandidates()
	if err != nil {
		t.Fatal(err)
	}
	chosen := catV1.Candidates[0]

	cases := []struct {
		name     string
		yamlV2   string
		wantKind string
	}{
		{
			name: "endpoint_changed_invalidates_stamp_and_digest",
			yamlV2: `defaultModel: minimax/MiniMax-M4
custom_provider:
  zai-max:
    enabled: true
    api: anthropic-messages
    options:
      baseURL: https://zai-v2.example.invalid/v1
      apiKey: synth-key-1
    models:
      MiniMax-M4:
        reasoning: true
      glm-5.4:
        reasoning: false
`,
			wantKind: "execution_choice_stale",
		},
		{
			name: "whitelist_removed_chosen_model",
			yamlV2: `defaultModel: minimax/MiniMax-M4
custom_provider:
  zai-max:
    enabled: true
    api: anthropic-messages
    options:
      baseURL: https://zai-v1.example.invalid/v1
      apiKey: synth-key-1
    models:
      MiniMax-M4:
        reasoning: true
      glm-5.4:
        reasoning: false
    whitelist:
      - glm-5.4
`,
			wantKind: "execution_choice_stale",
		},
		{
			name: "provider_disabled",
			yamlV2: `defaultModel: minimax/MiniMax-M4
custom_provider:
  zai-max:
    enabled: false
    api: anthropic-messages
    options:
      baseURL: https://zai-v1.example.invalid/v1
      apiKey: synth-key-1
    models:
      MiniMax-M4:
        reasoning: true
`,
			wantKind: "execution_choice_stale",
		},
		{
			name: "default_model_switched_to_custom_provider",
			yamlV2: `defaultModel: custom_provider:zai-max/MiniMax-M4
custom_provider:
  zai-max:
    enabled: true
    api: anthropic-messages
    options:
      baseURL: https://zai-v1.example.invalid/v1
      apiKey: synth-key-1
    models:
      MiniMax-M4:
        reasoning: true
`,
			wantKind: "default_model_already_custom",
		},
		{
			name:     "malformed_host_yaml",
			yamlV2:   "defaultModel: [broken\n",
			wantKind: "credential_source_malformed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeSyntheticHomeFile(t, home, ".minimax/config.yaml", tc.yamlV2)
			_, err := SaveInitialMcodeExecutionPreference(McodeExecutionChoiceRequest{
				Provider:                chosen.Provider,
				Model:                   chosen.Model,
				ExpectedCredentialStamp: chosen.CredentialStamp,
				ExpectedConfigDigest:    catV1.ConfigDigest,
			})
			assertSourceKind(t, err, tc.wantKind)
			if _, statErr := os.Lstat(executionPrefPathForTest(t)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("失败场景不得写入 execution.json，statErr=%v", statErr)
			}
		})
	}
}

func TestMcodeExecutionChooseConcurrentRaceOnlyOneWins(t *testing.T) {
	home, _ := isolatedEnv(t)

	const hostYAML = `defaultModel: minimax/MiniMax-M4
custom_provider:
  alpha-gw:
    enabled: true
    api: openai
    options:
      baseURL: https://alpha.example.invalid/v1
      apiKey: synth-alpha
    models:
      MiniMax-M4:
        reasoning: true
  beta-gw:
    enabled: true
    api: anthropic-messages
    options:
      baseURL: https://beta.example.invalid/v1
      apiKey: synth-beta
    models:
      glm-5.4:
        reasoning: false
`
	writeSyntheticHomeFile(t, home, ".minimax/config.yaml", hostYAML)
	catalog, err := ListMcodeExecutionCandidates()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Candidates) != 2 {
		t.Fatalf("期望 2 个候选，得到 %d", len(catalog.Candidates))
	}

	const workers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	profs := make([]ProfileConfig, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		cand := catalog.Candidates[i%2]
		go func(idx int, c McodeExecutionCandidate) {
			defer wg.Done()
			<-start
			profs[idx], errs[idx] = SaveInitialMcodeExecutionPreference(McodeExecutionChoiceRequest{
				Provider:                c.Provider,
				Model:                   c.Model,
				ExpectedCredentialStamp: c.CredentialStamp,
				ExpectedConfigDigest:    catalog.ConfigDigest,
			})
		}(i, cand)
	}
	close(start)
	wg.Wait()

	wins := 0
	var winner ProfileConfig
	for i := 0; i < workers; i++ {
		if errs[i] == nil {
			wins++
			winner = profs[i]
		} else {
			assertSourceKind(t, errs[i], "execution_preference_already_set")
		}
	}
	if wins != 1 {
		t.Fatalf("并发双端争用必须严格只有一个成功，实际成功 %d 次", wins)
	}

	// 落盘结果必须可读且与唯一赢家一致，且无残留临时文件
	got, err := PreviewAgentProfile(AgentMcode)
	if err != nil {
		t.Fatalf("并发结束后 PreviewAgentProfile 失败：%v", err)
	}
	if got != winner {
		t.Fatalf("最终生效偏好与唯一赢家不一致：got=%+v winner=%+v", got, winner)
	}
	entries, err := os.ReadDir(filepath.Dir(executionPrefPathForTest(t)))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != executionPrefFileName {
		t.Fatalf("并发后不应残留临时文件：%v", entries)
	}
}
