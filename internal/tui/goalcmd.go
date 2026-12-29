package tui

import "strings"

// GoalVerb 是 G/ 目标生命周期命令的动作。
type GoalVerb string

const (
	GoalAdd    GoalVerb = "add"
	GoalEdit   GoalVerb = "edit"
	GoalOff    GoalVerb = "off"
	GoalOn     GoalVerb = "on"
	GoalCancel GoalVerb = "esc"
)

// GoalCommand 是一次纯语法识别的 G/ 命令。本文件只负责识别前端指令，不发请求；
// 新建、追加、编辑、暂停、恢复和取消由任务页的 dispatchGoalCommand 按领域规则分派。
type GoalCommand struct {
	Verb    GoalVerb
	Content string
}

// goalVerbs 是全部已定义的 G/ 动作，按名字长度降序匹配，避免前缀互相抢占；其余动词不识别。
var goalVerbs = []struct {
	name string
	verb GoalVerb
}{
	{"add", GoalAdd},
	{"edit", GoalEdit},
	{"off", GoalOff},
	{"esc", GoalCancel},
	{"on", GoalOn},
}

// ParseGoalCommand 识别形如 "G/add内容"、"G/edit内容"、"G/off"、"G/on"、"G/esc" 的命令。
// 只接受输入起点处的 G/；动词必须紧跟，内容可以直接贴着动词，也可以用空白分隔。
func ParseGoalCommand(text string) (GoalCommand, bool) {
	trimmed := strings.TrimLeft(text, " 	")
	rest, ok := strings.CutPrefix(trimmed, "G/")
	if !ok {
		return GoalCommand{}, false
	}
	for _, item := range goalVerbs {
		if strings.HasPrefix(rest, item.name) {
			return GoalCommand{Verb: item.verb, Content: strings.TrimSpace(rest[len(item.name):])}, true
		}
	}
	return GoalCommand{}, false
}

// Note 是不在默认输入或目标面板时给出的提示：语法已识别，但本只读页不产生副作用。
func (c GoalCommand) Note() string {
	return "G/" + string(c.Verb) + "：语法已识别；G/ 命令只在统一输入或目标面板执行，本页不新建、追加或改动任何目标"
}
