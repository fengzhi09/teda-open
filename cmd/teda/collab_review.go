package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"

	"teda/internal/backendlaunch"
	"teda/internal/uiprotocol"
)

const collabReviewUsage = `用法：
  teda collab review

说明：
  查看当前工程受管后台的协作复核是否就绪，标准输出为可机读 JSON，只含 status 与固定的 gaps 码。
  身份、工程路径、时间窗口与阈值均来自受信宿主配置与后台，本命令没有对应参数。
  只发现当前工程已登记的受管后台；后台未授权或不可用时失败，不输出结果。
`

// runCollabReview 是 teda collab review 子命令入口。它不接受任何参数，只发现当前工程登记的受管后台，
// 调用 ui.collab.review，并在授权成功后把结果以 JSON 写到 out；错误信息不含凭据。
func runCollabReview(ctx context.Context, args []string, out io.Writer) error {
	set := newFlagSet("collab review")
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(out, collabReviewUsage)
			return err
		}
		return errors.New("collab review 参数错误，输入 teda collab review --help 查看用法")
	}
	if set.NArg() > 0 {
		return errors.New("collab review 不接受参数")
	}
	root, err := os.Getwd()
	if err != nil {
		return errors.New("无法读取当前工作目录")
	}
	handle, err := backendlaunch.DiscoverManaged(ctx, backendlaunch.ManagedConnectOptions{Root: root})
	if err != nil {
		return errors.New("teda collab review 需要当前工程已登记的受管后台")
	}
	defer func() { _ = handle.Release() }()

	var result uiprotocol.CollabReviewOut
	if err := handle.Client.Call(ctx, uiprotocol.FuncCollabReview, uiprotocol.CollabReviewArgs{}, &result); err != nil {
		return errors.New("teda collab review 未获授权或后台不可用")
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}
