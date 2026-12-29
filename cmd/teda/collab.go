package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"teda/internal/backendlaunch"
	"teda/internal/uiprotocol"
)

const collabUsage = `用法：
  teda collab [--task ID]
  teda collab enable [--project 已登记根] [--task 原任务ID]
  teda collab view [--project 已登记根] [--task 原任务ID | --saved-task]
  teda collab meet open|show
  teda collab review
  teda collab dispatch --task ID [--confirm | --reconcile]

说明：
  teda collab [--task ID] 查看当前工程受管后台的协作岗位视图，标准输出为可机读 JSON：
  实际后台工作空间标识、协作空间标识、登记工程 ref、现任授权代次，
  以及每个岗位的修订、在线实例数与可执行容量；给出 --task 时另含该任务的 ID 与修订。
  岗位、主机、代次与心跳只来自受信宿主配置，本命令没有对应参数；
  没有可用岗位时 roles 为空数组，空结果同样是有效结果。
  只连接当前工程已登记的受管共享后台：未登记时直接失败，
  不启动临时后台，也不接受 --backend、--backend-config 或其他替代地址；
  后台未运行时可能拉起这个已登记的受管后台。
  后台未启用协作（缺少受信 collab.json 或未显式启用）时返回拒绝。

  后台停止时也能启用或查看本机只读视图，前提是工程已登记、原任务已知或已有确认许可：
    teda collab enable --task 原任务ID [--project 已登记根]
    teda collab view --task 原任务ID [--project 已登记根]
    teda collab view --saved-task [--project 已登记根]
  带 --task 或 --saved-task 的既有原任务查看不会启动后台或执行所有者。
  enable 先在本机终端只读预览登记项目、私有身份与原任务修订，按 y 才确认，
  且只写入本机只读查看许可；n/Esc 取消，不写许可、不启动后台、不创建账本；
  enable 拒绝非终端输入，拒绝时同样不写入任何许可；enable 不接受 --saved-task；
  提示末尾的 ? 可查看提示，不影响确认。
  范围仅限本机只读：跨机关闭，不授予执行权限，费用为 0；
  到期时间明确显示，过期后须重新运行 enable 显式启用。
  view 不写入或续期查看许可，也不创建偏好。后台运行时读取只读路由。
  view --task 与 view --saved-task 在后台停止时只读已确认许可和既有原任务快照，显示暂无实时观测。
  view --saved-task 只读取本工程已确认许可绑定的唯一原任务，不再填写任务号；不能与显式 --task 同用。
  许可不存在、无任务绑定、已过期、与登记工程/配置修订/任务修订不一致或宿主授权已撤权/到期时直接拒绝，
  说明原因并提示运行 teda collab enable --task 原任务ID 明确确认；不会猜测、枚举或回带其他工程数据。
  --saved-task 自身不等于启用：没有有效已确认许可时不会写入、续期或授予任何许可。
  --project 可省略，只用于定位既有的已登记工程根（便于从其他目录运行），不会登记或配对新工程；
  省略时取当前目录。

  不带 --task 且不带 --saved-task 时没有不启动的保证：不带子命令的 teda collab 与
  不带 --task 的 view 在后台未运行时都可能拉起已登记的受管后台；不带 --task 的 enable 只在显式确认之后才可能拉起。

  开工会的打开与查看另见 teda collab meet --help（open / show）。
  teda collab review 检查当前工程受管后台的协作复核是否就绪，只发现已在运行的后台。
  teda collab dispatch 预览把任务派给协作岗位，--confirm 实际启动，--reconcile 对账已有派发，
  详见 teda collab dispatch --help。
`

// runCollab 是 teda collab 子命令入口。只经 backendlaunch.ConnectManaged 连接当前工程登记的受管共享后台，
// 沿用该连接的授权令牌调用 ui.collab.get，并把结果以 JSON 写到 out。
func runCollab(ctx context.Context, args []string, out io.Writer) error {
	// teda collab meet open|show 另有自己的参数，在解析 --task 之前分流。
	if len(args) > 0 && args[0] == "meet" {
		return runCollabMeet(ctx, args[1:], out)
	}
	if len(args) > 0 && args[0] == "review" {
		return runCollabReview(ctx, args[1:], out)
	}
	if len(args) > 0 && args[0] == "dispatch" {
		return runCollabDispatch(ctx, args[1:], out)
	}
	set := newFlagSet("collab")
	task := set.String("task", "", "可选：任务 ID，视图绑定到该任务所属的登记工程")
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(out, collabUsage)
			return err
		}
		return errors.New("collab 参数错误，输入 teda collab --help 查看用法")
	}
	if set.NArg() > 0 {
		return errors.New("collab 不接受位置参数")
	}
	taskGiven := false
	set.Visit(func(f *flag.Flag) {
		if f.Name == "task" {
			taskGiven = true
		}
	})
	taskID := strings.TrimSpace(*task)
	if taskGiven && taskID == "" {
		return errors.New("--task 不能为空")
	}
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("无法读取当前工作目录：%w", err)
	}
	handle, err := backendlaunch.ConnectManaged(ctx, backendlaunch.ManagedConnectOptions{Root: root})
	if err != nil {
		return fmt.Errorf("teda collab 需要当前工程已登记的受管后台：%w", err)
	}
	defer func() { _ = handle.Release() }()

	var result uiprotocol.CollabGetOut
	if err := handle.Client.Call(ctx, uiprotocol.FuncCollabGet, uiprotocol.CollabGetArgs{TaskID: taskID}, &result); err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}
