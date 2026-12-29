package uiprotocol

// BudgetSettings 是参考预算策略。单价与免提醒阈值均以百万分之一货币单位保存；
// 单价按每百万 Token 计，0 表示未填写，Revision 用于乐观并发更新。
type BudgetSettings struct {
	Enabled      bool   `json:"enabled"`
	AutoSmall    bool   `json:"auto_small"`
	Model        string `json:"model"`
	Currency     string `json:"currency"`
	InputRate    int64  `json:"input_rate"`
	OutputRate   int64  `json:"output_rate"`
	Limit        int64  `json:"limit"`
	OutputTokens int    `json:"output_tokens"`
	Revision     uint64 `json:"revision"`
}

// BudgetGetArgs 是 ui.budget.get 的只读入参。
type BudgetGetArgs struct{ baseArgs }

// BudgetSetArgs 是 ui.budget.set 的入参；ExpectedBackendInstanceID 与 Settings.Revision 均须匹配当前值。
type BudgetSetArgs struct {
	baseArgs
	ExpectedBackendInstanceID string         `json:"expected_backend_instance_id"`
	Settings                  BudgetSettings `json:"settings"`
}

// BudgetOut 是 ui.budget.get 与 ui.budget.set 的输出。
type BudgetOut struct {
	Base
	Settings BudgetSettings `json:"settings"`
}
