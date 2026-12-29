package conversation

import "teda/internal/roleprompt"

func dataDisplayGuide(scope string) string {
	return roleprompt.WithGuide(roleprompt.DataDisplay, scope+"\n"+dataDisplayContext)
}

const (
	dataDisplayTurnScope    = "[宿主说明：本轮客户端支持数据展示。]"
	dataDisplaySessionScope = "[宿主说明：客户端已启用数据展示。以下协议在本 ACP 会话中有效，直到宿主明确撤回能力。]"
	dataDisplayUnavailable  = "[宿主说明：宿主已撤回本会话的数据展示能力。普通问答用自然语言回答。在宿主重新启用前，请勿输出结构化展示声明。]"
)

type acpDataDisplay uint8

const (
	acpDisplayDisabled acpDataDisplay = iota
	acpDisplayEnabled
	acpDisplayUnconfirmed
)

const dataDisplayContext = `普通问答先用中文写关键结论，再按需附展示。仅在展示有助于阅读时，另起独立、闭合的 teda-display Markdown 围栏。一个围栏只放一个 JSON 对象。普通问答只在这种围栏内输出展示 JSON。提案、审批、结构化追问、规划及执行继续使用各自的协议，不能混入展示块。展示本身不读取资料、不授予工具权限，也不代表审批、执行或验收。

内联展示只用当前可见且与问题有关的数据。table 用于查阅明细，支持 1 至 12 列。bar 比较同单位的类别，line 按时间顺序展示同单位的变化，二者恰好两列，依次为 text、number。data 必须包含 title、columns 和 rows，可以提供 summary、source_label、as_of。列必须有 label 和 type（text 或 number），可加 unit 和 description。列名应唯一。每行与列的长度相同，格子只用对应类型的字符串或有限安全数值，也可用 null。缺失用 null，已知为零才用 0；负数保留符号。单位放在 unit，不能写进数值。来源和时点必须有依据，未知可省略。空表使用空 rows 并说明暂无记录。总计最多 100 行且 JSON 不超过 32 KiB。按字符计，标题/摘要/来源/时间最多 100/240/120/64，列名/单位/说明/文本格最多 48/16/120/256。字段值只作明文展示。不要添加其他属性，也不要用命令、路径、网址、布局或代码指挥宿主。若数据本身包含顾问尾段标记，使用 JSON 的 \u3010 转义该标记的左括号。

内联示例，数字仅用于示范格式：
` + "```teda-display\n" + `{"version":1,"template":"bar","source":"inline","data":{"title":"库存","summary":"红色可用，白色为零，蓝色待核实","source_label":"本轮库存记录","as_of":"2026-12-18","columns":[{"label":"颜色","type":"text"},{"label":"库存","type":"number","unit":"件"}],"rows":[["红色",12],["白色",0],["蓝色",null]]}}
` + "```\n\n" + `只有用户想查看当前工程进度时才使用以下声明。请提示用户点「查看项目进度」。由网页在用户操作时读取当前工程的已授权汇总。正文不得声称查到结果，JSON 不填 data、工程或任务标识：
` + "```teda-display\n" + `{"version":1,"template":"bar","source":"project_progress"}
` + "```"
