# 编码套件 · 交付一份可审查的补丁

> 更新时间 2026-12-29 22:18（修改记录见 [changelog.md](changelog.md)）

[套件清单](catalog.json)中的 `teda/coding` 是实验样品。输入是一个可独立验收的目标，输出是冻结补丁和针对同一补丁的报告。适合有可重复行为检查的小型功能变更与缺陷修复。产物交给用户复核，禁止自动合入、推送或部署。

## 一次目标怎样交付

在“商品卡改版”议题下，要求“可售库存低于 5 件时提醒，只改 stock.js”。L3 固定目标修订、可读来源、工作区、权限、套件与验收器版本。L2 选用 mcode 或 Codex，负责制定计划和执行。一个步骤不要求对应一次模型请求。独立检查读取冻结的产物，不能把实施者的结束语当作报告。

```mermaid
flowchart TD
    A[brief 明确行为与排除项] --> B[baseline 读取工程基线]
    A --> C[rules 取获准的规则与证据]
    B --> D[plan L2 设计可验收改动]
    C --> D
    D --> E[approve 核对范围与授权]
    E --> F[before 在基线复现目标差异]
    F --> G[implement 隔离修改并自测]
    G --> H[freeze 固定补丁与摘要]
    H --> I[bind 核对验收对象与版本]
    I --> J[behavior 独立运行测试]
    I --> K[spec 需求与范围]
    I --> L[standards 工程规范]
    J --> M[verdict 汇总三项结论]
    K --> M
    L --> M
```

图示省略跨步数据引用。机器定义见[执行图](coding.execute.json)和[验收图](coding.verify.json)。两图共用一个发布引用，任何一图或所需依赖变化都需重新验证。[Go 执行器](../../internal/codingsop/workflow.go)按依赖运行 8 个执行节点和 5 个验收节点。`run.ref` 对应宿主注册的处理方法。离线测试将两份 JSON 与 Go 节点逐项核对，JSON 不提供可执行代码。

`plan` 调用[内置提示词 API](../../internal/codingsop/prompt_plan.go) 的 `GeneratePlan`。模型只返回计划建议，目标文件要在授权候选内，每步文件还要在计划内。用户拒绝时，执行在写入前停止。计划 API 当前只在 Go 包内提供，尚无对外 HTTP 或 MCP 接口。

```sh
go test -count=1 -v ./internal/codingsop -run 'TestStock|TestProbe'
```

[库存样品](../../internal/codingsop/stock_test.go)用合成计划、批准和修改，真实运行 Node.js 验证行为。可用上面的命令复跑。

## 两套开源方法怎样进入 TEDA

按正式发布标签固定 [pstack v0.9.185](https://github.com/michael-denyer/pstack-claude/releases/tag/v0.9.185) 和 [Matt Skills v1.3.2](https://github.com/mattpocock/skills/releases/tag/v1.3.2)。[清单](catalog.json)记录提交号。下表记录方法来源，运行时无需加载两套插件或继承它们的权限。

| 入口 | 采用的方法 | TEDA 要检查的结果 |
| --- | --- | --- |
| brief、baseline、rules | Matt 的[领域建模](https://github.com/mattpocock/skills/blob/d1478fcb140db0b93c0c8df17bcfd311844749d0/skills/engineering/domain-modeling/SKILL.md)与[需求规格](https://github.com/mattpocock/skills/blob/d1478fcb140db0b93c0c8df17bcfd311844749d0/skills/engineering/to-spec/SKILL.md) | 目标记录业务术语、行为、排除项和证据。先区分可售库存与仓库总数。规则冲突时通过 `ask_user` 澄清。 |
| plan、approve | pstack 的[架构设计](https://github.com/michael-denyer/pstack-claude/blob/9f54600a9446925935fd23ce4454272769a2b9d2/plugins/pstack/skills/architect/SKILL.md)与[功能开发](https://github.com/michael-denyer/pstack-claude/blob/9f54600a9446925935fd23ce4454272769a2b9d2/plugins/pstack/skills/poteto-mode/playbooks/feature.md)，Matt 的[任务拆分](https://github.com/mattpocock/skills/blob/d1478fcb140db0b93c0c8df17bcfd311844749d0/skills/engineering/to-tickets/SKILL.md) | L2 提交贯穿实现和验证的改动单元、依赖和受影响文件。改变公共接口时列出候选方案与影响。L3 核对可写范围和独立测试入口，单独取授权。 |
| before、implement | pstack 的[缺陷复现](https://github.com/michael-denyer/pstack-claude/blob/9f54600a9446925935fd23ce4454272769a2b9d2/plugins/pstack/skills/tdd/SKILL.md)与 Matt 的[行为测试](https://github.com/mattpocock/skills/blob/d1478fcb140db0b93c0c8df17bcfd311844749d0/skills/engineering/tdd/SKILL.md) | 确认旧版在预期行为上失败。L2 在隔离副本内按行为逐项修改并重测，提交候选和自测证据。 |
| freeze、bind | pstack 的[恢复记录](https://github.com/michael-denyer/pstack-claude/blob/9f54600a9446925935fd23ce4454272769a2b9d2/plugins/pstack/skills/poteto-mode/references/resume-storage.md)和[决策记录](https://github.com/michael-denyer/pstack-claude/blob/9f54600a9446925935fd23ce4454272769a2b9d2/plugins/pstack/skills/show-me-your-work/SKILL.md) | 宿主固定工作区、基线、目标修订、运行、补丁摘要与检查点。恢复时重新核对授权和版本。 |
| behavior、spec、standards | pstack 的[实际验证](https://github.com/michael-denyer/pstack-claude/blob/9f54600a9446925935fd23ce4454272769a2b9d2/plugins/pstack/skills/principle-prove-it-works/SKILL.md)与 Matt 的[双维度审查](https://github.com/mattpocock/skills/blob/d1478fcb140db0b93c0c8df17bcfd311844749d0/skills/engineering/code-review/SKILL.md) | 在受信环境独立运行行为测试。分别比对目标与排除项、仓库明确的工程规范，报告分开保存。 |
| verdict | TEDA 的[验收图](coding.verify.json) | 三项同版且全部通过才交付。缺证据则阻塞，任一失败则退回并说明原因。 |

## 运行约束

工程规范检查应用按需组合处理方法。重复路由可比较直接分支、泛型方法表和有序方法元组列表。保留能消除重复且不模糊授权、顺序、错误处理的写法。不能仅凭引入设计模式判定改进。

- `request.*` 来自宿主确认的输入或固定引用。步骤只能消费祖先步骤的具名输出。所有依赖完成并且前置条件满足才可推进。宿主按步骤重查权限。
- 基线已经符合要求时报告“无需修改”。测试环境出错、没有可运行检查或实际失败原因不符时暂停。不得靠改弱验收器或扩大写权限使测试通过。
- 审批绑定本次计划、工作区、验收器和有效期。拒绝后不生成写入。恢复时若基线或目标变化，重新规划并确认。重试由运行时另开运行，图内没有返回边。
- Jev 可在获准候选中建议标签和工具，并按准则评估资料相关性。唯一且确定的操作由代码直接选择。模型评分无权跳过测试和独立复核。

## 最小对照

[库存用例](cases.json)固定 1、4、5、9 四个输入。只判断恰好等于 4 的改动必须因输入 1 而失败。将边界写成小于等于 5 的改动必须因输入 5 而失败。正确修改若同时改了未授权文件，范围检查仍拒绝。另在一个非演示工程复用两图，替换目标、规则与受信验收器，检查节点没有写死库存判断。
