// Package roleprompt 加载并保存用户维护的角色提示词文件为不可变快照，不接模型、不执行角色。
package roleprompt

import (
	"errors"
	"io/fs"
	"os"
)

// PresalesLanguage is the optional guide shared by both buyer interpretation calls.
const PresalesLanguage = "presales-language"

// DataDisplay is the optional guide for negotiated chat data displays.
const DataDisplay = "data-display"

// Entry 是可编辑角色的目录项。Status 供管理页说明角色使用方式。
type Entry struct {
	Role   string `json:"role"`
	Title  string `json:"title"`
	Group  string `json:"group"`
	Status string `json:"status"`
}

// Catalog 定义可编辑角色的白名单及管理页展示顺序。
var Catalog = []Entry{
	{"l2-summary", "L2 执行总结", "经验与复盘", "经验候选按次使用"},
	{"l3-experience", "L3 经验提炼", "经验与复盘", "经验候选按次使用"},
	{"l5", "L5 异步治理", "治理与维护", "治理按次使用"},
	{"l3-debug", "L3 诊断", "治理与维护", "治理按次使用"},
	{"l3-adviser", "L3 改进顾问", "治理与维护", "治理按次使用"},
	{"l3-fix", "L3 修复", "治理与维护", "治理按次使用"},
	{"l3-verify", "L3 独立复核", "治理与维护", "治理按次使用"},
	{"l4-route", "L4 路由", "路由与委托", "治理按次使用"},
	{"l3-domain", "L3 领域委托", "路由与委托", "角色模板"},
	{"l1-action", "L1 动作", "路由与委托", "角色模板"},
	{"chat", "普通对话", "业务入口", "支持加载"},
	{"adviser", "目标顾问", "业务入口", "支持加载"},
	{"workspace", "工程对话", "业务入口", "候选模板"},
	{"draft-question", "草稿追问", "业务入口", "支持加载"},
	{"diagnostic", "会话诊断", "业务入口", "支持加载"},
	{"coding-plan", "编程规划", "业务入口", "支持加载"},
	{"coding-execute", "编程执行", "业务入口", "支持加载"},
	{PresalesLanguage, "售前原话理解", "业务入口", "可选加载"},
	{DataDisplay, "对话数据展示", "业务入口", "可选加载"},
	{"action-offer", "工具提案", "业务入口", "候选模板"},
}

// roles 由 Catalog 派生，是包内实际校验所用的白名单。
var roles = catalogRoles()

func catalogRoles() []string {
	list := make([]string, len(Catalog))
	for i, entry := range Catalog {
		list[i] = entry.Role
	}
	return list
}

// Snapshot 是单次 Load 得到的不可变快照；文件更新后要到下次 Load 才生效。
type Snapshot struct {
	Role   string `json:"role"`
	Text   string `json:"text"`
	SHA256 string `json:"sha256"`
}

// Load 读取已受信任目录 dir 下白名单角色的当前提示词：优先 <role>.md，仅当其不存在时才回退到旧的 <role>.txt。
// 字节原样保留、不展开模板、不缓存；拒绝符号链接、目录、空白、无效 UTF-8 与 NUL。
func Load(dir, role string) (Snapshot, error) {
	return load(dir, role, false)
}

// LoadForEdit 允许管理页在已有目录中打开尚无文件的数据展示模板。
func LoadForEdit(dir, role string) (Snapshot, error) {
	return load(dir, role, role == DataDisplay)
}

func load(dir, role string, allowMissing bool) (Snapshot, error) {
	root, err := openRoot(dir, role)
	if err != nil {
		return Snapshot{}, err
	}
	defer root.Close()
	snap, _, err := readPrompt(root, role)
	if allowMissing && errors.Is(err, fs.ErrNotExist) {
		return Snapshot{Role: role}, nil
	}
	return snap, err
}

// readPrompt 读取角色当前正文及其文件权限位；两者都不存在时报告首选的 .md 不存在。
func readPrompt(root *os.Root, role string) (Snapshot, fs.FileMode, error) {
	snap, perm, mdErr := readFile(root, role, "文件", role+".md")
	if mdErr == nil || !errors.Is(mdErr, fs.ErrNotExist) {
		return snap, perm, mdErr
	}
	snap, perm, err := readFile(root, role, "文件", role+".txt")
	if errors.Is(err, fs.ErrNotExist) {
		return Snapshot{}, 0, mdErr
	}
	return snap, perm, err
}
