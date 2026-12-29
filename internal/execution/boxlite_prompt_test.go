package execution

import (
	"strings"
	"testing"

	"teda/internal/runmodel"
)

func TestBoxLiteExecutionPromptKeepsAcceptanceAndScopesMcodeSelfTest(t *testing.T) {
	const goal = "交付后在浏览器点击下一关。独立验收执行 Node.js 检查输入边界。"
	spec := runmodel.RunSpec{Spec: runmodel.TaskSpec{Goal: goal}}
	for _, agent := range []string{"mcode", "codex"} {
		prompt := buildBoxLiteExecutionPrompt(t.Context(), spec, agent, "Network: approved host model route only.")
		if !strings.Contains(prompt, goal) || !strings.Contains(prompt, "独立验收的待核验项") {
			t.Fatalf("%s lost the original acceptance criteria or handoff", agent)
		}
		for _, line := range []string{"tools.read 和 tools.write", "不要调用 shell 或启动 Node.js、Python 等外部进程自测"} {
			if strings.Contains(prompt, line) != (agent == "mcode") {
				t.Fatalf("%s scope does not match the native tools: %q", agent, line)
			}
		}
	}
}
