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

const collabOnboardingUsage = `用法：
  teda collab enable [--project 已登记根] [--task 原任务ID]
  teda collab view [--project 已登记根] [--task 原任务ID | --saved-task]

说明：
  启用或查看本机协作只读视图，结果以可机读 JSON 输出；
  enable 在此之前还会在终端打印预览与确认提示。
  对已登记工程的已知原任务，可在后台停止时用单条 enable 命令启用：
  填写 --task 并回车（--project 可省略），再按 y 一次确认。
  带 --task 或 --saved-task 的既有原任务查看都不会启动后台或执行所有者。
  --task 绑定既有原任务 ID 与修订，只接受属于该登记工程的原任务。
  --saved-task 只用于 view：读取本工程已确认查看许可中绑定的唯一原任务，不填写任务号；
  许可不存在、无任务绑定、已到期、与登记工程/配置修订/任务修订不一致，或宿主授权已撤权/到期时
  都直接拒绝并说明原因，不会猜测或枚举其他任务，也不会回带其他工程的数据。
  无有效绑定时请在本机终端运行 teda collab enable --task 原任务ID 明确确认。
  enable 不接受 --saved-task；--saved-task 不能与显式 --task 同时使用。
  --project 可省略，只用于定位既有的已登记工程根（便于从其他目录运行），不会登记或配对新工程，
  未登记时直接拒绝；省略时取当前目录。

  enable 先在本机终端只读预览登记项目、私有身份、原任务修订与查看许可状态，再要求单键确认：
  按 y 才确认，且只写入本机只读查看许可，不创建账本；
  n/Esc/EOF 取消，不写许可、不启动后台、不创建账本。
  提示末尾的 ? 可查看提示，不影响确认。
  enable 需要在本机终端交互，拒绝非终端输入，拒绝时不写入任何许可。
  范围仅限本机只读：跨机关闭，不授予执行权限，费用为 0；
  到期时间明确显示，过期后须重新运行 enable 显式启用。

  view 不写入或续期查看许可，也不创建偏好。后台运行时读取只读路由。
  view --task 与 view --saved-task 在后台停止时只读已确认许可和既有原任务快照，显示暂无实时观测。
  view --task 与 view --saved-task 不启动后台，也不创建锁文件或写入账本。
  --saved-task 只认已确认的既有许可，不会续期或改写成新的代次；无有效许可时直接失败。
  不带 --task 且不带 --saved-task 时没有不启动的保证：view 在后台未运行时可能拉起已登记的受管后台；
  不带 --task 的 enable 只在显式确认之后才可能拉起。
`

// runCollabOnboarding 是本机协作只读视图的 enable/view 交互入口，支持已登记工程与已知原任务
// 在后台停止时单命令启用或只读查看；交互、冷态快照核对与写入校验由宿主侧 backendlaunch 完成，
// 确认成功后返回真实状态与同一原任务引用 JSON；给出 --task 且后台未运行时不会启动后台或执行所有者。
func runCollabOnboarding(ctx context.Context, action string, args []string, out io.Writer) error {
	set := newFlagSet("collab " + action)
	project := set.String("project", "", "可选：已登记工程根，只用于定位既有受管登记")
	task := set.String("task", "", "可选：既有原任务 ID，视图绑定该任务")
	savedTask := set.Bool("saved-task", false, "仅 view：读取已确认查看许可绑定的原任务")
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(out, collabOnboardingUsage)
			return err
		}
		return fmt.Errorf("collab %s 参数错误，输入 teda collab %s --help 查看用法", action, action)
	}
	if set.NArg() > 0 {
		return fmt.Errorf("collab %s 不接受位置参数", action)
	}
	taskGiven := false
	savedTaskGiven := false
	set.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "task":
			taskGiven = true
		case "saved-task":
			savedTaskGiven = true
		}
	})
	if action != "view" && savedTaskGiven {
		return errors.New("--saved-task 仅用于 teda collab view，enable 不接受该参数")
	}
	if savedTaskGiven && taskGiven {
		return errors.New("--saved-task 不能与显式 --task 同时使用")
	}
	if savedTaskGiven && (savedTask == nil || !*savedTask) {
		return errors.New("--saved-task 不接受 false；要按已保存原任务查看请仅使用 --saved-task，普通查看请省略该参数")
	}
	useSavedTask := savedTaskGiven
	if taskGiven && strings.TrimSpace(*task) == "" {
		return errors.New("--task 不能为空")
	}
	taskID := strings.TrimSpace(*task)
	root := strings.TrimSpace(*project)
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("无法读取当前工作目录：%w", err)
		}
		root = wd
	}
	opt := backendlaunch.CollabViewOptions{Root: root, TaskID: taskID, SavedTask: useSavedTask}
	var err error
	var result uiprotocol.CollabLocalViewOut
	if action == "view" {
		result, err = backendlaunch.ViewCollabView(ctx, opt)
	} else {
		result, err = backendlaunch.RunCollabView(ctx, opt, os.Stdin, out)
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}
