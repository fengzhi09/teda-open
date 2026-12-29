package main

import (
	"bufio"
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

// collabDispatchProofMaxBytes 是从标准输入读取宿主批准令牌一行的字节上限：令牌是 32 字节的十六进制，
// 远小于此；超出即拒绝，不再读取。
const collabDispatchProofMaxBytes = 1024

const collabDispatchUsage = `用法：
  teda collab dispatch --task ID
  teda collab dispatch --task ID --confirm
  teda collab dispatch --task ID --reconcile

说明：
  预览把当前工程的一个真实任务派给协作岗位，标准输出为可机读 JSON：
  后台先核对受信宿主配置与当前后台、登记工程一致且现任代次未到期，任务确属该工程
  且现行目标明确关联它；再只用任务与修订、目标与规格修订、原运行、配对空间和授权代次，
  构造宿主固定能力 synthetic-build v1 的受控合成输入，返回其内容摘要与字节数。

  不带旗标只预览，不执行：不写账本，不启动处理器，不产生产物或心跳，也不输出任务内容；
  不需要批准，输出的 approval.status 为 missing，executable 为 false。

  --confirm 实际启动，--reconcile 对账已有派发，两者互斥，且都须持有绑定本预览的宿主批准：
  批准令牌只从标准输入读一行，不放参数，不输出也不写日志。后台先核对任务的规格修订与授权代次
  仍与预览一致，再只在本机派发与执行；成功时 approval.status 为 approved，并在 receipt 中给出
  dispatch_id、artifact 的摘要与字节数、execution_count。回执只是本机派发的执行记录，不是对任务或目标的独立验收。
  能力、修订、运行、空间、代次与摘要都由后台决定，本命令只有 --task、--confirm、--reconcile 三个参数。
`

// runCollabDispatch 是 teda collab dispatch 子命令入口，由 runCollab 按首个位置参数分派。
// 与 teda collab 一样只经 backendlaunch.ConnectManaged 连接当前工程登记的受管共享后台，
// 沿用该连接的授权令牌调用 ui.collab.dispatch，并把结果以 JSON 写到 out。
// 只有选定 --confirm 或 --reconcile 时才从标准输入读宿主批准令牌；令牌不进参数、输出或日志。
func runCollabDispatch(ctx context.Context, args []string, out io.Writer) error {
	set := newFlagSet("collab dispatch")
	task := set.String("task", "", "必填：要预览派发的任务 ID")
	confirm := set.Bool("confirm", false, "实际启动派发；与 --reconcile 互斥，宿主批准令牌从标准输入读一行")
	reconcile := set.Bool("reconcile", false, "对账已有派发；与 --confirm 互斥，宿主批准令牌从标准输入读一行")
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(out, collabDispatchUsage)
			return err
		}
		return errors.New("collab dispatch 参数错误，输入 teda collab dispatch --help 查看用法")
	}
	if set.NArg() > 0 {
		return errors.New("collab dispatch 不接受位置参数")
	}
	if *confirm && *reconcile {
		return errors.New("collab dispatch 的 --confirm 与 --reconcile 互斥，只能选一个")
	}
	taskID := strings.TrimSpace(*task)
	if taskID == "" {
		return errors.New("collab dispatch 需要 --task 指定任务 ID")
	}
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("无法读取当前工作目录：%w", err)
	}
	handle, err := backendlaunch.ConnectManaged(ctx, backendlaunch.ManagedConnectOptions{Root: root})
	if err != nil {
		return fmt.Errorf("teda collab dispatch 需要当前工程已登记的受管后台：%w", err)
	}
	defer func() { _ = handle.Release() }()

	request := uiprotocol.CollabDispatchArgs{TaskID: taskID, Action: uiprotocol.CollabDispatchActionPreview}
	if *confirm || *reconcile {
		// 宿主批准令牌只在这里从标准输入读一行，只交给后台。
		proof, err := readCollabDispatchProof(os.Stdin)
		if err != nil {
			return err
		}
		request.Action = uiprotocol.CollabDispatchActionStart
		if *reconcile {
			request.Action = uiprotocol.CollabDispatchActionReconcile
		}
		request.ApprovalProof = proof
	}
	var result uiprotocol.CollabDispatchOut
	if err := handle.Client.Call(ctx, uiprotocol.FuncCollabDispatch, request, &result); err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

// readCollabDispatchProof 从标准输入读宿主批准令牌：只读一行，字节数有上限，超出或为空即报错。
// 令牌只返回给调用处交给后台，错误文本不含它。
func readCollabDispatchProof(in io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(in, collabDispatchProofMaxBytes)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errors.New("collab dispatch 无法从标准输入读取宿主批准令牌")
	}
	proof := strings.TrimSpace(string(line))
	if proof == "" || len(line) >= collabDispatchProofMaxBytes {
		return "", errors.New("collab dispatch 的宿主批准令牌须是标准输入中的一行")
	}
	return proof, nil
}
