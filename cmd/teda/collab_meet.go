package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode"

	"teda/internal/backendlaunch"
	"teda/internal/uiprotocol"
)

const collabMeetUsage = `用法：
  teda collab meet open --task ID --command ID --event start|routine
  teda collab meet show --task ID
  teda collab meet opinion --task ID --topic ID --request ID --receipt SIDE_TALK_COMMAND
  teda collab meet resolve --task ID --topic ID --command ID --round N --resolution TEXT
                       --assign ROLE=WORK --sample REF --review-owner ROLE
  teda collab meet resolicit --task ID --topic ID --command ID --round N

说明：
  open 按命令号打开原任务的开工会，show 只查看该任务在当前绑定下的议题与已记录的处置观察，
  opinion 凭现有 SideTalk 接手 accept 后再 resolve 的正式回执，为指定议题的必要意见待办追加结果证据引用，
  resolve 按命令号为指定议题的当前轮次记录已确认纪要、分工、核验样本与复查负责人，并把结案待办记回原任务，
  resolicit 在岗位换版后按命令号为指定议题开启新的征询轮次。
  标准输出为可机读 JSON；show 只读，没有记录时保留为空，不推断为未开。
  open 只接受 --task、--command 与 --event；show 只用 --task；
  opinion 只接受 --task、--topic、--request 与 --receipt，不接受命令号与事件。
  resolve 只接受 --task、--topic、--command、--round、--resolution、--assign、--sample 与 --review-owner，
  不接受事件、待办请求 ID 与回执；--round 取 show 给出的议题当前轮次，
  --assign 与 --sample 可重复，--assign 的形式为 岗位=工作，--sample 为不含空白的样本引用。
  resolicit 只接受 --task、--topic、--command 与 --round，不接受事件、待办请求 ID、回执与结案数据项；
  --round 取 show 给出的议题当前轮次（旧轮次）。
  --event 只接受 start（开工）或 routine（例行沟通）。
  议题只由受信宿主配置中的开工会规则、看板上原任务的真实目标与任务阶段决定，
  本命令不能指定身份、工程、目标、修订、规则、岗位或授权。
  同一任务、命令号与输入再次 open 返回原回执，不重复处理。
  opinion 不消费普通咨询答复、邀请或未核验文本，也不采信自报身份或意见内容；
  没有受信回执时拒绝且不改动议题，show 仍保留待办。重复追加同一结果证据引用幂等。
  resolve 的分工与复查负责人只能落在议题的真实席位上，岗位修订以账本现任记录为准，本命令不登记岗位；
  必要意见仍缺失，或必开会议缺少分工、核验样本与复查负责人时拒绝结案，待办保留，本命令不代岗位补交意见。
  同一命令号与同一输入再次 resolve 返回原记录，输入不同则拒绝。
  resolve 只写协作账本的会议记录：新任务执行、发布与独立复查仍由原入口负责，本命令没有外部行动。
  resolicit 的席位与修订只取账本现任岗位，至少一个席位的修订已变才开新轮；
  新轮只补发当前轮次的必要意见待办，旧轮意见只作历史，补交仍走 opinion，本命令不代岗位作答，也不结案。
  议题已结案、岗位没有换版、轮次不符或现任授权已变化时拒绝且不改动议题；
  同一命令号与同一输入再次 resolicit 返回原结果，不重复开轮，输入不同则拒绝。
  resolicit 只写协作账本的会议记录，不改动岗位池、原任务与处置观察，本命令没有外部行动。

  open、opinion、resolve 与 resolicit 与 teda collab 相同，只连接当前工程已登记的受管共享后台：未登记时直接失败，
  不启动临时后台，也不接受 --backend、--backend-config 或其他替代地址。
  show 只连接已经在运行的受管后台，不启动任何进程；后台未运行时直接失败。
  后台未启用协作开工会（缺少受信 collab.json 或未显式启用）时返回拒绝。
`

var collabMeetTokenPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// runCollabMeet 是 teda collab meet 子命令入口，有 open、show、opinion、resolve 与 resolicit 五个动作，请求只带各自动作的受限数据项。
// open、opinion、resolve 与 resolicit 经 backendlaunch.ConnectManaged 连接当前工程登记的受管共享后台，与 teda collab 相同；
// show 经 backendlaunch.DiscoverManaged 只连接已经在运行的受管后台，不启动任何进程。
// 五者都调用 ui.collab.meet，并把结果以 JSON 写到 out。
func runCollabMeet(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("collab meet 需要 open、show、opinion、resolve 或 resolicit，输入 teda collab meet --help 查看用法")
	}
	action := args[0]
	if action == "-h" || action == "--help" {
		_, err := io.WriteString(out, collabMeetUsage)
		return err
	}
	if action != uiprotocol.CollabMeetOpen && action != uiprotocol.CollabMeetShow &&
		action != uiprotocol.CollabMeetOpinion && action != uiprotocol.CollabMeetResolve &&
		action != uiprotocol.CollabMeetResolicit {
		return fmt.Errorf("未知的 collab meet 动作 %q，输入 teda collab meet --help 查看用法", action)
	}
	meetArgs, err := parseCollabMeetArgs(action, args[1:], out)
	if err != nil {
		// open --help 等已写出用法：立即成功返回，不带着未解析的参数去发现或连接后台。
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("无法读取当前工作目录：%w", err)
	}
	connect, need := backendlaunch.ConnectManaged, "已登记的受管后台"
	if action == uiprotocol.CollabMeetShow {
		connect, need = backendlaunch.DiscoverManaged, "已经在运行的受管后台"
	}
	handle, err := connect(ctx, backendlaunch.ManagedConnectOptions{Root: root})
	if err != nil {
		return fmt.Errorf("teda collab meet %s 需要当前工程%s：%w", action, need, err)
	}
	defer func() { _ = handle.Release() }()

	var result uiprotocol.CollabMeetOut
	if err := handle.Client.Call(ctx, uiprotocol.FuncCollabMeet, meetArgs, &result); err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

// parseCollabMeetArgs 解析并校验一个 collab meet 动作的参数。只接受该动作自己的数据项：
// open 用 --task、--command 与 --event，show 只用 --task，opinion 用 --task、--topic、--request 与 --receipt，
// resolve 用 --task、--topic、--command、--round、--resolution、可重复的 --assign 与 --sample 以及 --review-owner，
// resolicit 用 --task、--topic、--command 与 --round（议题当前轮次，即旧轮次）；
// 位置参数、空值与格式错误都在连接后台之前拒绝。后台仍会按同一合同再校验一次。
// 遇到 --help 时把用法写到 out 并返回 flag.ErrHelp：调用方据此立即成功返回；用法写出失败时返回该错误。
func parseCollabMeetArgs(action string, args []string, out io.Writer) (uiprotocol.CollabMeetArgs, error) {
	set := newFlagSet("collab meet " + action)
	task := set.String("task", "", "必填：原任务 ID")
	var command, event, topic, request, receipt, resolution, reviewOwner *string
	var round *int
	var assigns, samples repeatedFlags
	switch action {
	case uiprotocol.CollabMeetOpen:
		command = set.String("command", "", "必填：命令号")
		event = set.String("event", "", "必填：start 或 routine")
	case uiprotocol.CollabMeetOpinion:
		topic = set.String("topic", "", "必填：议题 ID")
		request = set.String("request", "", "必填：待办请求 ID")
		receipt = set.String("receipt", "", "必填：SideTalk 接手命令号")
	case uiprotocol.CollabMeetResolve:
		topic = set.String("topic", "", "必填：议题 ID")
		command = set.String("command", "", "必填：命令号")
		round = set.Int("round", 0, "必填：议题当前轮次，取 show 给出的 round")
		resolution = set.String("resolution", "", "必填：已确认的会议纪要")
		set.Var(&assigns, "assign", "必填，可重复：岗位=工作")
		set.Var(&samples, "sample", "必填，可重复：核验样本引用，不含空白")
		reviewOwner = set.String("review-owner", "", "必填：复查负责人岗位")
	case uiprotocol.CollabMeetResolicit:
		topic = set.String("topic", "", "必填：议题 ID")
		command = set.String("command", "", "必填：命令号")
		round = set.Int("round", 0, "必填：议题当前轮次（旧轮次），取 show 给出的 round")
	}
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// 不能返回零值参数与 nil：调用方会继续发现并连接后台。帮助写出后以 flag.ErrHelp 结束解析。
			if _, writeErr := io.WriteString(out, collabMeetUsage); writeErr != nil {
				return uiprotocol.CollabMeetArgs{}, writeErr
			}
			return uiprotocol.CollabMeetArgs{}, flag.ErrHelp
		}
		return uiprotocol.CollabMeetArgs{}, fmt.Errorf("collab meet %s 参数错误，输入 teda collab meet %s --help 查看用法", action, action)
	}
	if set.NArg() > 0 {
		return uiprotocol.CollabMeetArgs{}, fmt.Errorf("collab meet %s 不接受位置参数", action)
	}
	meetArgs := uiprotocol.CollabMeetArgs{Action: action, TaskID: strings.TrimSpace(*task)}
	switch action {
	case uiprotocol.CollabMeetShow:
		if meetArgs.TaskID == "" {
			return uiprotocol.CollabMeetArgs{}, errors.New("--task 不能为空")
		}
		return meetArgs, nil
	case uiprotocol.CollabMeetOpinion:
		meetArgs.TopicID = strings.TrimSpace(*topic)
		meetArgs.EvidenceRequestID = strings.TrimSpace(*request)
		meetArgs.Receipt = strings.TrimSpace(*receipt)
		if meetArgs.TaskID == "" || meetArgs.TopicID == "" || meetArgs.EvidenceRequestID == "" || meetArgs.Receipt == "" {
			return uiprotocol.CollabMeetArgs{}, errors.New("collab meet opinion 的 --task、--topic、--request 与 --receipt 都不能为空")
		}
		if !collabMeetTokenPattern.MatchString(meetArgs.TopicID) || !collabMeetTokenPattern.MatchString(meetArgs.EvidenceRequestID) ||
			!collabMeetTokenPattern.MatchString(meetArgs.Receipt) {
			return uiprotocol.CollabMeetArgs{}, errors.New("--topic、--request 或 --receipt 格式不正确")
		}
		return meetArgs, nil
	case uiprotocol.CollabMeetResolve:
		meetArgs.TopicID, meetArgs.CommandID = strings.TrimSpace(*topic), strings.TrimSpace(*command)
		meetArgs.Round, meetArgs.Resolution, meetArgs.ReviewOwner = *round, strings.TrimSpace(*resolution), strings.TrimSpace(*reviewOwner)
		return collabMeetResolveArgs(meetArgs, assigns, samples)
	case uiprotocol.CollabMeetResolicit:
		meetArgs.TopicID, meetArgs.CommandID = strings.TrimSpace(*topic), strings.TrimSpace(*command)
		meetArgs.Round = *round
		if meetArgs.TaskID == "" || meetArgs.TopicID == "" || meetArgs.CommandID == "" || meetArgs.Round <= 0 {
			return uiprotocol.CollabMeetArgs{}, errors.New("collab meet resolicit 的 --task、--topic、--command 与 --round 都不能为空，--round 须为正数")
		}
		if !collabMeetTokenPattern.MatchString(meetArgs.TopicID) || !collabMeetTokenPattern.MatchString(meetArgs.CommandID) {
			return uiprotocol.CollabMeetArgs{}, errors.New("--topic 或 --command 格式不正确")
		}
		return meetArgs, nil
	}
	meetArgs.CommandID, meetArgs.Event = strings.TrimSpace(*command), strings.TrimSpace(*event)
	switch {
	case meetArgs.TaskID == "" || meetArgs.CommandID == "":
		return uiprotocol.CollabMeetArgs{}, errors.New("collab meet open 的 --task 与 --command 不能为空")
	case meetArgs.Event != uiprotocol.CollabMeetEventStart && meetArgs.Event != uiprotocol.CollabMeetEventRoutine:
		return uiprotocol.CollabMeetArgs{}, errors.New("--event 只接受 start 或 routine")
	}
	return meetArgs, nil
}

// collabMeetResolveArgs 校验 resolve 的数据项并整理分工与核验样本。--task、--topic、--command、--round、
// --resolution、--assign、--sample 与 --review-owner 都必须给出：议题、命令号与复查负责人岗位是单段紧凑标识，
// 轮次为正，纪要与复查负责人非空；每条 --assign 须为 岗位=工作，岗位为单段紧凑标识且工作非空；
// 每个 --sample 为不含空白的非空引用。岗位是否为议题的真实席位由后台按账本现任岗位核对，这里不推断。
func collabMeetResolveArgs(meetArgs uiprotocol.CollabMeetArgs, assigns, samples repeatedFlags) (uiprotocol.CollabMeetArgs, error) {
	if meetArgs.TaskID == "" || meetArgs.TopicID == "" || meetArgs.CommandID == "" || meetArgs.Round <= 0 ||
		meetArgs.Resolution == "" || meetArgs.ReviewOwner == "" || len(assigns) == 0 || len(samples) == 0 {
		return uiprotocol.CollabMeetArgs{}, errors.New(
			"collab meet resolve 的 --task、--topic、--command、--round、--resolution、--assign、--sample 与 --review-owner 都不能为空")
	}
	if !collabMeetTokenPattern.MatchString(meetArgs.TopicID) || !collabMeetTokenPattern.MatchString(meetArgs.CommandID) ||
		!collabMeetTokenPattern.MatchString(meetArgs.ReviewOwner) {
		return uiprotocol.CollabMeetArgs{}, errors.New("--topic、--command 或 --review-owner 格式不正确")
	}
	for _, item := range assigns {
		positionID, work, ok := strings.Cut(item, "=")
		positionID, work = strings.TrimSpace(positionID), strings.TrimSpace(work)
		if !ok || !collabMeetTokenPattern.MatchString(positionID) || work == "" {
			return uiprotocol.CollabMeetArgs{}, errors.New("--assign 须为 岗位=工作，且岗位格式正确、工作不能为空")
		}
		meetArgs.Assignments = append(meetArgs.Assignments, uiprotocol.CollabMeetAssignmentArgs{PositionID: positionID, Work: work})
	}
	for _, sample := range samples {
		sample = strings.TrimSpace(sample)
		if sample == "" || strings.IndexFunc(sample, unicode.IsSpace) >= 0 {
			return uiprotocol.CollabMeetArgs{}, errors.New("--sample 不能为空且不能含空白")
		}
		meetArgs.Samples = append(meetArgs.Samples, sample)
	}
	return meetArgs, nil
}
