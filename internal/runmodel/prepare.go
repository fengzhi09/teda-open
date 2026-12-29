package runmodel

import "context"

// Preparation 是任务私有目录的准备结果。目录布局由 Preparer 实现决定，调用方只使用返回的路径，
// 不得自行拼接。Baseline 是源工程的基线产物 ID，写入 RunSpec。
type Preparation struct {
	TaskDir   string
	Workspace string   // 任务私有执行副本，准备后写入 RunSpec.Spec.Workspace.Root
	ReadOnly  []string // 任务私有只读参考副本，准备后写入 RunSpec.Spec.Workspace.ReadOnly
	Baseline  ArtifactID
}

// Preparer 把已批准 TaskSpec 中的 source root 与只读参考复制到任务私有目录，并固定基线。
// Prepare 不调用模型、不修改原目录；失败时不留下可被 Execute 使用的半成品。
// taskruntime 用返回值改写 RunSpec 的副本，Task 记录继续保存原始授权。
type Preparer interface {
	Prepare(ctx context.Context, spec RunSpec) (Preparation, error)
}

// 接口方法表达式固定本包对外的精确签名。
var _ func(Preparer, context.Context, RunSpec) (Preparation, error) = Preparer.Prepare
