package tui

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// Operation 是操作入口。字母只表示操作，对象使用完整名称；按对象分配字母的旧方案已撤回。
type Operation string

const (
	OpNew     Operation = "new"
	OpEdit    Operation = "edit"
	OpList    Operation = "list"
	OpUse     Operation = "use"
	OpClose   Operation = "close"
	OpRemove  Operation = "remove"
	OpView    Operation = "view"
	OpHelp    Operation = "help"
	OpInstall Operation = "install"
)

// OpRetry 是任务对象的重试操作。它不进入通用操作表，通用九操作保持不变。
const OpRetry Operation = "retry"

type opDef struct {
	key   byte
	op    Operation
	label string
}

// operations 是唯一的操作定义表，帮助与补全共用这一张表。
var operations = []opDef{
	{'N', OpNew, "新建"}, {'E', OpEdit, "编辑"}, {'L', OpList, "列出"},
	{'U', OpUse, "选用"}, {'C', OpClose, "关闭"}, {'X', OpRemove, "移除"},
	{'V', OpView, "查看"}, {'H', OpHelp, "帮助"}, {'I', OpInstall, "安装"},
}

// taskOps 是任务对象专用的操作字母。它不进入通用操作表，通用九操作保持不变。
var taskOps = []opDef{{'R', OpRetry, "重试"}}

// Resource 是对象名称。已登记不代表业务能力已实现。
type Resource string

const (
	ResTask    Resource = "task"
	ResAgent   Resource = "agent"
	ResTool    Resource = "tool"
	ResMcps    Resource = "mcps"
	ResPlugin  Resource = "plugin"
	ResSuite   Resource = "suite"
	ResSkill   Resource = "skill"
	ResSession Resource = "session"
	ResExp     Resource = "exp"
	ResFile    Resource = "file"
	ResPath    Resource = "path"
	ResSpa     Resource = "spa"
	ResSba     Resource = "sba"
	ResSwa     Resource = "swa"
	ResKg      Resource = "kg"
	ResHost    Resource = "host"
	ResIssue   Resource = "issue"
	ResPr      Resource = "pr"
	ResProj    Resource = "proj"
	ResVar     Resource = "var"
	ResEnv     Resource = "env"
)

type resDef struct {
	name  Resource
	label string
}

// resources 是唯一的对象定义表；不静默增加 mcp、knowledge 等别名。
var resources = []resDef{
	{ResTask, "任务"}, {ResAgent, "Agent"}, {ResTool, "工具"}, {ResMcps, "MCP 服务"},
	{ResPlugin, "插件"}, {ResSuite, "能力套件"}, {ResSkill, "Skill 技能"}, {ResSession, "会话"},
	{ResExp, "经验"}, {ResFile, "文件"}, {ResPath, "路径"}, {ResSpa, "Super-agent，超级 Agent"},
	{ResSba, "Sub-agent，子 Agent"}, {ResSwa, "Swarm agents，Agent 群组"}, {ResKg, "Knowledge，知识"},
	{ResHost, "主机"}, {ResIssue, "Issue 问题记录"}, {ResPr, "Pull request，合并请求"},
	{ResProj, "项目"}, {ResVar, "变量"}, {ResEnv, "环境"},
}

// wired 是本轮真实接入的组合：只有 session、file、skill、kg 提供只读适配器。
var wired = map[Resource][]Operation{
	ResSession: {OpList, OpUse, OpView},
	ResFile:    {OpList, OpUse, OpView},
	ResSkill:   {OpList, OpUse, OpView},
	ResKg:      {OpList, OpUse, OpView},
}

func opByKey(c byte) (opDef, bool) {
	return findVal(operations, func(d opDef) bool { return d.key == c })
}

// opByKeyIn 在通用操作表之外追加任务专用字母。
func opByKeyIn(extra []opDef, c byte) (opDef, bool) {
	if def, ok := opByKey(c); ok {
		return def, true
	}
	return findVal(extra, func(d opDef) bool { return d.key == c })
}

func opByName(op Operation) (opDef, bool) {
	return findVal(operations, func(d opDef) bool { return d.op == op })
}

func resourceByName(name string) (resDef, bool) {
	return findVal(resources, func(d resDef) bool { return string(d.name) == name })
}

func resourcesWithPrefix(prefix string) []resDef {
	out := []resDef{}
	for _, def := range resources {
		if strings.HasPrefix(string(def.name), prefix) {
			out = append(out, def)
		}
	}
	return out
}

// resourceNames 返回全部已登记对象名，供帮助与补全共用。
func resourceNames() []string {
	out := make([]string, 0, len(resources))
	for _, def := range resources {
		out = append(out, string(def.name))
	}
	return out
}

// comboWired 判断操作与对象的组合是否已有真实适配器；帮助操作始终可用。
// 对象必须写全：没有明确 Resource 的查询不接入任何来源。
func comboWired(op Operation, res Resource) bool {
	return op == OpHelp || slices.Contains(wired[res], op)
}

func opLabel(op Operation) string {
	if def, ok := opByName(op); ok {
		return string(def.key) + "@ " + def.label
	}
	return string(op)
}

func resourceLabel(res Resource) string {
	if def, ok := resourceByName(string(res)); ok {
		return string(def.name) + "（" + def.label + "）"
	}
	return string(res)
}

// notWiredNote 是未接入组合的明确提示；不产生假条目，也不假成功。
func notWiredNote(op Operation, res Resource) string {
	return opLabel(op) + " " + resourceLabel(res) + "：该组合尚未接入，本轮只读，不产生任何副作用"
}

// helpNote 输出某对象已接入的操作；对象为空时输出全部操作与对象。
func helpNote(res Resource) string {
	if res == "" {
		ops := make([]string, 0, len(operations))
		for _, def := range operations {
			ops = append(ops, string(def.key)+"@ "+def.label)
		}
		return "操作：" + strings.Join(ops, "  ") + "；对象：" + strings.Join(resourceNames(), " ")
	}
	if _, ok := resourceByName(string(res)); !ok {
		return "未登记的对象：" + string(res)
	}
	list := wired[res]
	if len(list) == 0 {
		return resourceLabel(res) + "：本轮未接入任何操作，只识别语法"
	}
	names := make([]string, 0, len(list))
	for _, op := range list {
		names = append(names, opLabel(op))
	}
	return resourceLabel(res) + " 已接入：" + strings.Join(names, "、") + "；其余操作未接入"
}

// Match 是一次有效的操作入口匹配结果：简单字段记录，不建 AST。
type Match struct {
	Operation  Operation
	Resource   Resource // 完整对象名；类型未补全或尚未输入时为空
	TypePrefix string   // 未完整输入的对象名前缀，用于补全
	Query      string   // 关键词，可以包含空白
	ExplicitID string   // # 之后的字面标识
	HasID      bool
	Span       [2]int // 需要替换的字节范围：操作字母起点到光标
}

func (m Match) queryOrID() string {
	if m.HasID {
		return m.ExplicitID
	}
	return m.Query
}

func isBoundaryBefore(text string, i int) bool {
	if i < 0 || i >= len(text) {
		return true
	}
	switch text[i] {
	case ' ', '\t', '\n', '\r', '(', '[', '{', '<':
		return true
	}
	if i > 0 {
		if r, size := utf8.DecodeLastRuneInString(text[:i+1]); size > 1 {
			return r == '（' || r == '「' || r == '《' || r == '【'
		}
	}
	return false
}

// cutAtNextEntryIn 按给定的操作字母表截断 rest。
func cutAtNextEntryIn(rest string, lookup opLookup) string {
	for p := 1; p < len(rest); p++ {
		if rest[p] == '@' && rest[p-1] != '\\' {
			if _, ok := lookup(rest[p-1]); ok && p-2 >= 0 && isBoundaryBefore(rest, p-2) {
				return rest[:p-1]
			}
		}
	}
	return rest
}

// opLookup 按字母查操作定义。
type opLookup func(byte) (opDef, bool)

type scannedEntry struct {
	op           opDef
	span         [2]int
	name         string
	tail         string
	emptyRest    bool
	spaceAfterAt bool
}

// scanCommandToken 从光标左侧向左定位最近的有效操作入口并拆出对象名与尾部参数。
func scanCommandToken(text string, cursor int, lookup opLookup) (scannedEntry, bool) {
	cursor = clampInt(cursor, 0, len(text))
	left := text[:cursor]
	at := -1
	var op opDef
	for p := len(left) - 1; p >= 0; p-- {
		if left[p] != '@' || p == 0 || left[p-1] == '\\' {
			continue
		}
		if def, ok := lookup(left[p-1]); ok && isBoundaryBefore(left, p-2) {
			at, op = p, def
			break
		}
	}
	if at < 0 {
		return scannedEntry{}, false
	}
	rest := cutAtNextEntryIn(left[at+1:], lookup)
	se := scannedEntry{op: op, span: [2]int{at - 1, cursor}}
	if rest == "" {
		se.emptyRest = true
		return se, true
	}
	if rest[0] == ' ' || rest[0] == '\t' {
		se.spaceAfterAt = true
		return se, true
	}
	end := strings.IndexAny(rest, " \t#")
	if end < 0 {
		end = len(rest)
	}
	se.name, se.tail = rest[:end], rest[end:]
	return se, true
}

func applyMatchTail(m *Match, tail string) {
	if strings.HasPrefix(tail, "#") {
		m.HasID, m.ExplicitID = true, tail[1:]
	} else if tail != "" {
		m.Query = strings.TrimLeft(tail, " \t")
	}
}

// MatchCommand 以光标为界向左找最近的有效操作入口，只用光标左侧文本做后缀匹配。
//
// 有效入口要求：@ 左侧紧邻一个操作字母，字母左侧是起点、空白或开括号；
// 被反斜杠转义的入口与普通邮箱不触发；光标右侧不参与。
// @ 后必须是对象名：@ 后紧跟空白的写法一律不识别，不做跨来源查询。
func MatchCommand(text string, cursor int) (Match, bool) {
	return matchCommand(text, cursor, opByKey)
}

// MatchTaskCommand 只识别任务与 Agent 对象的入口，并接受任务专用的重试字母。
// 其它对象与其它操作在任务界面不识别，避免把会话选择器的语义带进来。
func MatchTaskCommand(text string, cursor int) (Match, bool) {
	match, ok := matchCommand(text, cursor, func(c byte) (opDef, bool) { return opByKeyIn(taskOps, c) })
	if !ok || (match.Resource != ResTask && match.Resource != ResAgent) {
		return Match{}, false
	}
	return match, true
}

func matchCommand(text string, cursor int, lookup opLookup) (Match, bool) {
	se, ok := scanCommandToken(text, cursor, lookup)
	if !ok || se.spaceAfterAt {
		return Match{}, false
	}
	m := Match{Operation: se.op.op, Span: se.span}
	if se.emptyRest {
		return m, true
	}
	switch {
	case se.name == "":
		// 直接出现 #：类型未给出。
	case resourceByNameOK(se.name):
		m.Resource = Resource(se.name)
	default:
		if len(resourcesWithPrefix(se.name)) == 0 {
			return Match{}, false
		}
		m.TypePrefix = se.name
	}
	applyMatchTail(&m, se.tail)
	return m, true
}

func resourceByNameOK(name string) bool {
	_, ok := resourceByName(name)
	return ok
}
