package goalcheck

import "encoding/json"

// Assertion 是一条经用户确认的声明式验收断言，与 backendlaunch.AcceptanceAssertion 完全一致：
// 只含普通数据，不含命令、可执行脚本或宿主执行的代码。
//
// Path 必须是候选内的干净相对路径，不接受绝对路径、.. 或反斜杠；JSONPath 与 Value 仅用于
// 结构化断言。ValidateAssertions 等方法由后续单元接入，本类型本身不做任何文件 IO。
type Assertion struct {
	Kind     string          `json:"kind"`
	Name     string          `json:"name,omitempty"`
	Path     string          `json:"path"`
	Text     string          `json:"text,omitempty"`
	JSONPath []string        `json:"json_path,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}
