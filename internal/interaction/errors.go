// Package interaction 提供 TEDA L3 统一受控动作引擎的公共契约、授权校验、
// 单次领取持久化、回执与私有证据隔离核心。
//
// 本包仅管理受控动作协议与编排核心，不直接执行真实浏览器或操作系统 UI 操作；
// 具体驱动由后续独立包实现并经 Registry 注册。
package interaction

import "errors"

var (
	// ErrInvalidInput 表示请求参数缺失、格式非法或未通过结构校验。
	ErrInvalidInput = errors.New("interaction: 无效输入")
	// ErrNotFound 表示请求的授权、提案、领取、回执或证据不存在。
	ErrNotFound = errors.New("interaction: 目标记录不存在")
	// ErrUntrustedCaller 表示调用方角色无权执行该受信操作（如工具调用方尝试自行批准或授权）。
	ErrUntrustedCaller = errors.New("interaction: 非受信调用方无权执行此操作")
	// ErrForbidden 表示操作违反安全边界或缺少访问权限。
	ErrForbidden = errors.New("interaction: 操作被拒绝")
	// ErrScopeDenied 表示当前有效授权不包含该动作所需的独立权限作用域。
	ErrScopeDenied = errors.New("interaction: 缺少对应动作权限作用域")
	// ErrTargetOutOfScope 表示站点、路径、应用或窗口超出当前授权范围。
	ErrTargetOutOfScope = errors.New("interaction: 目标站点或窗口超出授权范围")
	// ErrCrossGoal 表示尝试跨目标复用授权、提案、回执或读取证据。
	ErrCrossGoal = errors.New("interaction: 禁止跨目标访问或复用")
	// ErrSensitiveTargetRejected 表示目标控件或输入为敏感/密码/全屏内容，被安全策略拒绝。
	ErrSensitiveTargetRejected = errors.New("interaction: 拒绝操作敏感控件或敏感明文")
	// ErrCredentialLeakBlocked 表示参数或 URL 疑似携带凭据或密钥，被安全策略拦截。
	ErrCredentialLeakBlocked = errors.New("interaction: 检测到凭据或密钥特征，已拦截")
	// ErrGrantRevoked 表示关联授权已被撤销。
	ErrGrantRevoked = errors.New("interaction: 授权已撤销")
	// ErrGrantExpired 表示关联授权已过期。
	ErrGrantExpired = errors.New("interaction: 授权已过期")
	// ErrPermissionRevoked 表示因权限已撤销或失效，无法访问受保护证据或继续操作。
	ErrPermissionRevoked = errors.New("interaction: 权限已撤销，无法继续访问")
	// ErrDriverUnavailable 表示目标驱动未登记或当前不可用。
	ErrDriverUnavailable = errors.New("interaction: 驱动未登记或不可用")
	// ErrDriverDisabled 表示目标驱动已被停用。
	ErrDriverDisabled = errors.New("interaction: 驱动已停用")
	// ErrDriverMismatch 表示当前登记驱动的版本或实例与提案绑定不一致。
	ErrDriverMismatch = errors.New("interaction: 驱动版本或实例已变化")
	// ErrCapabilityUnsupported 表示驱动未声明支持该动作或权限作用域。
	ErrCapabilityUnsupported = errors.New("interaction: 驱动不支持所需能力")
	// ErrDriverDisconnected 表示与驱动通信中断或连接丢失。
	ErrDriverDisconnected = errors.New("interaction: 驱动连接中断")
	// ErrProposalExpired 表示提案已超过有效期。
	ErrProposalExpired = errors.New("interaction: 提案已过期")
	// ErrProposalRejected 表示提案已被用户拒绝。
	ErrProposalRejected = errors.New("interaction: 提案已被拒绝")
	// ErrProposalCanceled 表示提案已取消或已停止。
	ErrProposalCanceled = errors.New("interaction: 提案已取消")
	// ErrAlreadyDecided 表示提案已完成批准或拒绝决定，不能重复决定。
	ErrAlreadyDecided = errors.New("interaction: 提案已完成审批决定")
	// ErrApprovalBindingMismatch 表示批准提交的展示摘要、目标修订或主体与冻结提案不匹配。
	ErrApprovalBindingMismatch = errors.New("interaction: 批准与展示内容或目标修订绑定不匹配")
	// ErrRevisionConflict 表示目标修订已变更，旧提案或旧授权已失效。
	ErrRevisionConflict = errors.New("interaction: 目标修订已变更")
	// ErrContextDrifted 表示执行前实时观察发现对象身份、窗口焦点或上下文已漂移。
	ErrContextDrifted = errors.New("interaction: 目标对象或上下文已漂移")
	// ErrGoalStopped 表示目标或动作已收到停止请求，禁止继续派发。
	ErrGoalStopped = errors.New("interaction: 目标或动作已停止")
	// ErrAlreadyClaimed 表示已批准提案已被领取过，不可重复领取或重放。
	ErrAlreadyClaimed = errors.New("interaction: 提案已被领取，禁止重复执行")
	// ErrNotApproved 表示提案尚未获得受信用户批准。
	ErrNotApproved = errors.New("interaction: 提案未获批准")
	// ErrNotReconcilable 表示当前回执不需要或不支持只读核对。
	ErrNotReconcilable = errors.New("interaction: 当前回执状态不可核对")
	// ErrDeliveryInvalid 表示关联交付缺失、引用非法或不支持该核验模式。
	ErrDeliveryInvalid = errors.New("interaction: 交付绑定无效或缺少有效交付")
	// ErrDeliveryWithdrawn 表示关联交付已撤回或失效，禁止继续审批或执行。
	ErrDeliveryWithdrawn = errors.New("interaction: 关联交付已撤回或失效")
	// ErrDeliveryStale 表示关联交付已过时或已被更新版本替代（旧版本）。
	ErrDeliveryStale = errors.New("interaction: 关联交付已过时，仅允许核验最新有效交付")
	// ErrDeliveryTampered 表示关联交付正文、冻结补丁或独立副本预览已被篡改。
	ErrDeliveryTampered = errors.New("interaction: 交付内容或独立副本预览已被篡改")
	// ErrDeliveryVerificationMismatch 表示关联交付版本外部核验不一致，已停止同授权后续动作。
	ErrDeliveryVerificationMismatch = errors.New("interaction: 关联交付版本外部核验不一致，已停止后续动作")
	// ErrPracticeWindowRequired 表示客服草稿仅可填入已显式标记并绑定的练习窗口。
	ErrPracticeWindowRequired = errors.New("interaction: 目标窗口未绑定为获准练习窗口")
	// ErrClosed 表示动作引擎已关闭。
	ErrClosed = errors.New("interaction: 动作引擎已关闭")
	// ErrHostShutdown 是宿主真正退出时标记执行上下文的取消原因。
	// 宿主应在生命周期退出时使用 context.WithCancelCause 执行 cancel(ErrHostShutdown)；
	// 普通调用方取消或驱动内部取消不得使用该原因，以免被误判为宿主关闭。
	ErrHostShutdown = errors.New("interaction: 宿主生命周期退出")
)
