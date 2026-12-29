package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/boxlite"
	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const goalConversationFixtureToken = "goal-conversation-test"
const goalConversationFixtureID = "goal-reentry"

func TestGoalConversationChild(t *testing.T) {
	if os.Getenv("TEDA_TEST_GOAL_CONVERSATION_CHILD") != "1" {
		return
	}
	adviser := conversation.BoxLiteAdviser{
		Agent: "mcode", Model: "synthetic", ScopeRevision: os.Getenv("TEDA_TEST_GOAL_CONVERSATION_SCOPE"),
		Forward: func(context.Context, boxlite.Call) (boxlite.Reply, error) { return boxlite.Reply{}, nil },
		Run: func(ctx context.Context, turn boxlite.Turn) (boxlite.Report, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, os.Getenv("TEDA_TEST_GOAL_CONVERSATION_RECEIVER"), strings.NewReader(turn.Prompt))
			if err != nil {
				return boxlite.Report{}, err
			}
			req.Header.Set("X-Fixture-Run", turn.Name)
			httpClient := &http.Client{Transport: &http.Transport{}}
			defer httpClient.CloseIdleConnections()
			resp, err := httpClient.Do(req)
			if err != nil {
				return boxlite.Report{}, err
			}
			defer resp.Body.Close()
			reply, err := io.ReadAll(resp.Body)
			if err != nil {
				return boxlite.Report{}, err
			}
			turn.OnEvent(json.RawMessage(`{"result":{"sessionId":"synthetic-blank"}}`))
			frame, _ := json.Marshal(map[string]any{"method": "session/update", "params": map[string]any{
				"sessionId": "synthetic-blank", "update": map[string]any{
					"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": string(reply)},
				},
			}})
			turn.OnEvent(frame)
			return boxlite.Report{InstanceID: turn.Name, RelayReady: true, FileBoundary: true, Removed: true, StopReason: "end_turn"}, nil
		},
	}
	state := os.Getenv("TEDA_TEST_GOAL_CONVERSATION_STATE")
	svc, err := New(Config{
		Workspace: os.Getenv("TEDA_TEST_GOAL_CONVERSATION_WORKSPACE"), StateDir: state,
		Token: goalConversationFixtureToken, ChatGoalAdviser: true,
		BudgetSettingsPath: filepath.Join(state, "fixture-budget.json"), ChatTurnTimeout: 15 * time.Second,
		AdviserSandbox: &conversation.AdviserSandboxConfig{Required: true, BoxLiteAgents: map[string]conversation.BoxLiteAdviser{
			"mcode": adviser, "codex-acp": adviser,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	defer server.Close()
	fmt.Printf("%s %s\n", server.URL, svc.InstanceID())
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestGoalConversationFullRestartRPC(t *testing.T) {
	dir, workspace, other := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "xdg"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	var mu sync.Mutex
	prompts := map[string][]string{}
	guestIDs := map[string]bool{}
	interrupt := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		prompt := string(raw)
		_, input, _ := strings.Cut(prompt, "\n\n[当前用户输入]\n")
		guest := r.Header.Get("X-Fixture-Run")
		mu.Lock()
		prompts[input] = append(prompts[input], prompt)
		if guest == "" || guestIDs[guest] {
			t.Error("来宾标识为空或重复")
		}
		guestIDs[guest] = true
		mu.Unlock()
		if input == "中断样本" {
			close(interrupt)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		rule := "普通"
		if strings.Contains(prompt, "最新规则为双倍") {
			rule = "双倍"
		}
		if strings.HasPrefix(input, "回查") {
			pick := []string{"凭单-007/普通", "凭单-053/双倍"}
			if input == "回查后段" {
				pick = []string{"凭单-037/双倍", "凭单-074/双倍"}
			}
			for _, proof := range pick {
				if !strings.Contains(prompt, proof) {
					fmt.Fprint(w, "缺少凭单")
					return
				}
			}
			fmt.Fprint(w, strings.Join(pick, " "))
			return
		}
		fmt.Fprintf(w, "凭单-%s/%s", strings.TrimPrefix(input, "登记 "), rule)
	}))
	t.Cleanup(receiver.Close)

	makeGoal := func(workspace string) (*goalbook.Store, goalbook.Goal) {
		t.Helper()
		st, err := goalbook.OpenWorkspace(dir, workspaceIDForPath(workspace))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		topic, _, err := st.CreateTopic(goalbook.CreateTopicInput{Title: "逐笔登记"})
		if err != nil {
			t.Fatal(err)
		}
		g, _, err := st.CreateGoal(goalbook.CreateGoalInput{ID: goalConversationFixtureID, TopicID: topic.ID,
			Title: "检查记账", Objective: "逐笔保留凭单", Constraints: []string{"规则为普通"},
			Suite: &goalbook.SuiteBinding{SuiteID: "fixture", SuiteRevision: "1", Dimensions: &goalbook.Dimensions{Intent: "ledger"}}})
		if err != nil {
			t.Fatal(err)
		}
		return st, g
	}
	st, goal := makeGoal(workspace)
	_, _ = makeGoal(other)

	start := func(path, scope string) (*uiclient.Client, func(bool)) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestGoalConversationChild$")
		cmd.Env = append(os.Environ(), "TEDA_TEST_GOAL_CONVERSATION_CHILD=1",
			"TEDA_TEST_GOAL_CONVERSATION_WORKSPACE="+path, "TEDA_TEST_GOAL_CONVERSATION_STATE="+dir,
			"TEDA_TEST_GOAL_CONVERSATION_SCOPE="+scope, "TEDA_TEST_GOAL_CONVERSATION_RECEIVER="+receiver.URL)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		stop := func(crash bool) {
			once.Do(func() {
				if crash {
					_ = cmd.Process.Kill()
				}
				_ = stdin.Close()
				if err := cmd.Wait(); err != nil && !crash {
					t.Errorf("关闭测试后台: %v %s", err, &stderr)
				}
			})
		}
		t.Cleanup(func() { stop(true) })
		r := bufio.NewReader(stdout)
		line, err := r.ReadString('\n')
		fields := strings.Fields(line)
		if err != nil || len(fields) != 2 {
			stop(true)
			t.Fatalf("后台未报告地址和实例: %q %v %s", line, err, &stderr)
		}
		go func() { _, _ = io.Copy(io.Discard, r) }()
		cli, err := uiclient.New(uiclient.Config{URL: fields[0], InstanceID: fields[1], Token: goalConversationFixtureToken})
		if err != nil {
			t.Fatal(err)
		}
		return cli, stop
	}
	cli, stop := start(workspace, "full")
	firstInstance := cli.InstanceID()
	getArgs := func(client *uiclient.Client, id string) uiprotocol.GoalConversationGetArgs {
		return uiprotocol.GoalConversationGetArgs{ExpectedBackendInstanceID: client.InstanceID(),
			GoalID: goal.ID, AgentRef: "mcode", CommandID: id}
	}
	sendArgs := func(client *uiclient.Client, id, input string) uiprotocol.GoalConversationSendArgs {
		return uiprotocol.GoalConversationSendArgs{ExpectedBackendInstanceID: client.InstanceID(), GoalRevision: goal.SpecRevision,
			GoalID: goal.ID, AgentRef: "mcode", CommandID: id, Text: input}
	}
	waitTurn := func(client *uiclient.Client, id string) uiprotocol.GoalConversationTurn {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			out := callOK[uiprotocol.GoalConversationOut](t, client, uiprotocol.FuncGoalConversationGet, getArgs(client, id))
			if r := out.Turns[0]; r.Status != goalTurnPending {
				return r
			}
			time.Sleep(3 * time.Millisecond)
		}
		t.Fatalf("轮次 %s 未结算", id)
		return uiprotocol.GoalConversationTurn{}
	}

	var original [110][2]string
	for n := 1; n <= 110; n++ {
		if n == 21 {
			var err error
			goal, _, err = st.UpdateGoal(goalbook.UpdateGoalInput{GoalID: goal.ID, ReplaceConstraint: true, Constraints: []string{"最新规则为双倍"}})
			if err != nil {
				t.Fatal(err)
			}
		}
		if n == 56 {
			stop(false)
			stopped := time.Now()
			if value := os.Getenv("TEDA_GOAL_CONVERSATION_DOWNTIME_SECONDS"); value != "" {
				seconds, err := strconv.Atoi(value)
				if err != nil || seconds < 0 {
					t.Fatalf("无效停机秒数 %q", value)
				}
				time.Sleep(time.Duration(seconds) * time.Second)
			} else {
				time.Sleep(100 * time.Millisecond)
			}
			cli, stop = start(workspace, "full")
			if cli.InstanceID() == firstInstance {
				t.Fatal("停机之后的后台实例应变化")
			}
			t.Logf("后台进程完整退出 %.3f 秒，重启后实例标识已变化", time.Since(stopped).Seconds())
			stale := sendArgs(cli, "stale", "禁止派发")
			stale.ExpectedBackendInstanceID = firstInstance
			if got := callErr(t, cli, uiprotocol.FuncGoalConversationSend, stale).Code; got != uiprotocol.CodeBackendChanged {
				t.Fatalf("过期实例 %s", got)
			}
		}
		id := fmt.Sprintf("turn-%03d", n)
		input := fmt.Sprintf("登记 %03d", n)
		rule := "普通"
		if n >= 21 {
			rule = "双倍"
		}
		expected := fmt.Sprintf("凭单-%03d/%s", n, rule)
		args := sendArgs(cli, id, input)
		if n == 55 {
			args.TopicID, args.TopicTitle, args.TargetAgentRef = "audit", "核对凭单", "codex-acp"
			args.PinContextRefs, args.ExcludeContextRefs = []string{goal.ID}, []string{"turn-054"}
		}
		if n == 56 || n == 110 {
			input, expected = "回查前段", "凭单-007/普通 凭单-053/双倍"
			picks := []string{"turn-007", "turn-053"}
			if n == 110 {
				input, expected = "回查后段", "凭单-037/双倍 凭单-074/双倍"
				picks = []string{"turn-037", "turn-074"}
			}
			args.Text = input
			args.ContextCommandIDs = &picks
		}
		if n == 8 {
			args.Text += " token=ghp_fixtureshouldnotleaf"
			input += " token=[已遮蔽]"
			expected = "凭单-008 token=[已遮蔽]"
		}
		started := callOK[uiprotocol.GoalConversationOut](t, cli, uiprotocol.FuncGoalConversationSend, args)
		if len(started.Turns) != 1 || started.Turns[0].Sequence != uint64(n) {
			t.Fatalf("第 %d 轮受理回执 %+v", n, started)
		}
		done := waitTurn(cli, id)
		inputTime, inputErr := time.Parse(time.RFC3339Nano, done.InputAt)
		replyTime, replyErr := time.Parse(time.RFC3339Nano, done.ReplyAt)
		if inputErr != nil || replyErr != nil || replyTime.Before(inputTime) || started.Turns[0].InputAt != done.InputAt || started.Turns[0].ReplyAt != "" {
			t.Fatalf("第 %d 轮输入与回复时间错误，受理时 %q / %q，完成时 %q / %q", n, started.Turns[0].InputAt, started.Turns[0].ReplyAt, done.InputAt, done.ReplyAt)
		}
		original[n-1] = [2]string{done.InputAt, done.ReplyAt}
		if done.Status != goalTurnComplete || done.Reply != expected || done.Input != input || len(done.ContextSources) < 2 ||
			done.ContextSources[0].Revision != goal.SpecRevision || done.ContextSources[1].Kind != "verified_tags" {
			t.Fatalf("第 %d 轮终结回执 %+v expected=%q", n, done, expected)
		}
		replayed := callOK[uiprotocol.GoalConversationOut](t, cli, uiprotocol.FuncGoalConversationSend, args)
		if replayed.Turns[0].InputAt != done.InputAt || replayed.Turns[0].ReplyAt != done.ReplyAt || replayed.Turns[0].Status != goalTurnComplete || replayed.Turns[0].Sequence != uint64(n) {
			t.Fatalf("重放回执 %+v", replayed)
		}
		if n == 1 {
			for name, change := range map[string]func(*uiprotocol.GoalConversationSendArgs){
				"改议题":   func(a *uiprotocol.GoalConversationSendArgs) { a.TopicID = "other" },
				"改标题":   func(a *uiprotocol.GoalConversationSendArgs) { a.TopicTitle = "另一议题" },
				"改目标顾问": func(a *uiprotocol.GoalConversationSendArgs) { a.TargetAgentRef = "codex-acp" },
				"固定来源":  func(a *uiprotocol.GoalConversationSendArgs) { a.PinContextRefs = []string{goal.ID} },
				"排除来源":  func(a *uiprotocol.GoalConversationSendArgs) { a.ExcludeContextRefs = []string{goal.ID} },
			} {
				t.Run(name, func(t *testing.T) {
					changed := args
					change(&changed)
					if got := callErr(t, cli, uiprotocol.FuncGoalConversationSend, changed).Code; got != uiprotocol.CodeConflict {
						t.Fatalf("同号改参应冲突，得到 %s", got)
					}
				})
			}
		}
		args.Text += " 已修改"
		if got := callErr(t, cli, uiprotocol.FuncGoalConversationSend, args).Code; got != uiprotocol.CodeConflict {
			t.Fatalf("同号异文 %s", got)
		}
	}

	var reconciled []uiprotocol.GoalConversationTurn
	for {
		args := getArgs(cli, "")
		args.AfterSequence = uint64(len(reconciled))
		args.Limit = 17
		page := callOK[uiprotocol.GoalConversationOut](t, cli, uiprotocol.FuncGoalConversationGet, args)
		if len(page.Turns) == 0 {
			break
		}
		reconciled = append(reconciled, page.Turns...)
	}
	if len(reconciled) != 110 {
		t.Fatalf("持久账本共 %d 轮", len(reconciled))
	}
	mu.Lock()
	count := len(prompts)
	for i, r := range reconciled {
		if original[i] != [2]string{r.InputAt, r.ReplyAt} {
			t.Errorf("重启或分页读取改写了第 %d 轮消息时间", i+1)
		}
		received := prompts[r.Input]
		if len(received) != 1 || strings.Contains(received[0], "ghp_fixtureshouldnotleaf") {
			t.Errorf("发送次数或脱敏结果有误：%s (%d 次)", r.CommandID, len(received))
		}
	}
	mu.Unlock()
	if count != 110 {
		t.Fatalf("接收方实际收到 %d 个唯一输入", count)
	}

	differentAgent := getArgs(cli, "turn-007")
	differentAgent.AgentRef = "codex-acp"
	if got := callErr(t, cli, uiprotocol.FuncGoalConversationGet, differentAgent).Code; got != uiprotocol.CodeAccessDenied {
		t.Fatalf("不同顾问回查 %s", got)
	}
	otherClient, stopOther := start(other, "full")
	if got := callErr(t, otherClient, uiprotocol.FuncGoalConversationGet, getArgs(otherClient, "turn-007")).Code; got != uiprotocol.CodeNotFound {
		t.Fatalf("不同工程同目标编号回查 %s", got)
	}
	stopOther(false)

	crashed := sendArgs(cli, "crash-cut", "中断样本")
	callOK[uiprotocol.GoalConversationOut](t, cli, uiprotocol.FuncGoalConversationSend, crashed)
	select {
	case <-interrupt:
	case <-time.After(5 * time.Second):
		t.Fatal("接收方没有收到故障组请求")
	}
	stop(true)
	cli, stop = start(workspace, "full")
	crashed.ExpectedBackendInstanceID = cli.InstanceID()
	res := callOK[uiprotocol.GoalConversationOut](t, cli, uiprotocol.FuncGoalConversationSend, crashed)
	if res.Turns[0].Status != goalTurnUnconfirmed {
		t.Fatalf("中断后同号未保留未确认状态：%+v", res)
	}
	onlyCrash := []string{"crash-cut"}
	next := sendArgs(cli, "after-crash", "检查未确认记录")
	next.ContextCommandIDs = &onlyCrash
	if got := callErr(t, cli, uiprotocol.FuncGoalConversationSend, next).Code; got != uiprotocol.CodeAccessDenied {
		t.Fatalf("未结算记录恢复 %s", got)
	}
	mu.Lock()
	n := len(prompts[crashed.Text])
	mu.Unlock()
	if n != 1 {
		t.Fatalf("中断请求被派发 %d 次", n)
	}
	stop(false)

	cli, stop = start(workspace, "reduced")
	if got := callErr(t, cli, uiprotocol.FuncGoalConversationGet, getArgs(cli, "turn-007")).Code; got != uiprotocol.CodeAccessDenied {
		t.Fatalf("授权变更后可回查旧记录：%s", got)
	}
	oldTurns := []string{"turn-007"}
	next = sendArgs(cli, "reduced", "缩权后的新输入")
	next.ContextCommandIDs = &oldTurns
	if got := callErr(t, cli, uiprotocol.FuncGoalConversationSend, next).Code; got != uiprotocol.CodeAccessDenied {
		t.Fatalf("缩权后旧回执仍可选入：%s", got)
	}
	next.ContextCommandIDs = nil
	callOK[uiprotocol.GoalConversationOut](t, cli, uiprotocol.FuncGoalConversationSend, next)
	if recovered := waitTurn(cli, next.CommandID); recovered.Status != goalTurnComplete || len(recovered.ContextSources) != 2 {
		t.Fatalf("缩权后的新输入带有旧轮次：%+v", recovered)
	}
	stop(false)
	t.Log("110 轮逐笔对账通过。另核对进程中断、身份变化、工程隔离与目标授权范围收缩")
}
