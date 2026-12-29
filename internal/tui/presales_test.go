package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/backend"
	"teda/internal/presales"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type presalesTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newPresalesTestClock(t0 time.Time) *presalesTestClock {
	return &presalesTestClock{now: t0}
}

func (c *presalesTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *presalesTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func writePresalesTestFixture(
	t *testing.T,
	dir, store, team, brand string,
	rev int,
	collectedAt, expiresAt time.Time,
	products []map[string]any,
) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if len(products) == 0 {
		products = []map[string]any{
			{
				"receipt":      fmt.Sprintf("%s-R%d-01", store, rev),
				"store":        store,
				"sku":          store + "-W01",
				"name":         fmt.Sprintf("%s店直筒裙v%d", store, rev),
				"brand":        brand,
				"guide":        "G1",
				"tags":         []string{"纯色", "通勤"},
				"on_sale":      true,
				"currency":     "CNY",
				"price_fen":    28800,
				"stock":        5,
				"source":       fmt.Sprintf("pos-%s-v%d", store, rev),
				"collected_at": collectedAt.UTC().Format(time.RFC3339),
			},
		}
	}
	catalog := map[string]any{
		"schema":       presales.StoreSchema,
		"store":        store,
		"revision":     rev,
		"source":       fmt.Sprintf("pos-%s-v%d", store, rev),
		"collected_at": collectedAt.UTC().Format(time.RFC3339),
		"expires_at":   expiresAt.UTC().Format(time.RFC3339),
		"currency":     "CNY",
		"team":         team,
		"brands":       []string{brand},
		"guides": []map[string]any{
			{"id": "G1", "brand": brand, "revision": fmt.Sprintf("%d", rev), "section": "G1"},
		},
		"products": products,
	}
	raw, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		t.Fatalf("marshal store.json: %v", err)
	}
	files := map[string][]byte{
		"store.json":   raw,
		"team-rule.md": []byte("# 团队话术\n\n仅推荐本店在售有货款，严格遵守预算上限，绝不凑数。\n"),
		"guides.md":    []byte("# 品牌指南\n\n## G1\n适合通勤搭配浅色上衣。\n"),
		"evidence.md":  []byte(fmt.Sprintf("# 采集说明\n\n店铺 %s 团队 %s 修订 %d。\n", store, team, rev)),
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

type presalesRealHarness struct {
	svc         *backend.Service
	srv         *httptest.Server
	cli         *uiclient.Client
	peerCli     *uiclient.Client
	caps        uiprotocol.CapabilitiesOut
	wsDir       string
	managedProj string
	stateDir    string
	token       string
	clk         *presalesTestClock
}

func startPresalesRealHarness(t *testing.T, now time.Time, extraCfg func(*backend.Config)) *presalesRealHarness {
	t.Helper()
	wsDir := t.TempDir()
	managedProj := t.TempDir()
	stateDir := t.TempDir()
	token := "tui-presales-token-01"
	clk := newPresalesTestClock(now)

	cfg := backend.Config{
		Workspace:   wsDir,
		WorkspaceID: "ws-presales-tui-test",
		Token:       token,
		StateDir:    stateDir,
		Tasks: &backend.TasksConfig{
			Workspaces: []backend.TaskWorkspace{
				{Ref: "shop-proj", Label: "女装受管工程", Root: managedProj},
			},
		},
		Presales: &backend.PresalesConfig{Now: clk.Now},
	}
	if extraCfg != nil {
		extraCfg(&cfg)
	}
	svc, err := backend.New(cfg)
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	srv := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      token,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		srv.Close()
		svc.Close()
		t.Fatalf("uiclient.New cli: %v", err)
	}
	peerCli, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      token,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		srv.Close()
		svc.Close()
		t.Fatalf("uiclient.New peerCli: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		svc.Close()
	})
	var caps uiprotocol.CapabilitiesOut
	if err := cli.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, uiprotocol.CapabilitiesArgs{}, &caps); err != nil {
		t.Fatalf("capabilities.get: %v", err)
	}
	return &presalesRealHarness{
		svc:         svc,
		srv:         srv,
		cli:         cli,
		peerCli:     peerCli,
		caps:        caps,
		wsDir:       wsDir,
		managedProj: managedProj,
		stateDir:    stateDir,
		token:       token,
		clk:         clk,
	}
}

// presalesFakeRequest 解析 UI JSON 请求信封：request_id 由客户端注入在 func_args 内，
// 响应必须原样回填才能通过 uiclient 的关联校验。
func presalesFakeRequest(r *http.Request, instanceID string) (funcName string, base uiprotocol.Base) {
	raw, _ := io.ReadAll(r.Body)
	var env struct {
		FuncName string          `json:"func_name"`
		FuncArgs json.RawMessage `json:"func_args"`
	}
	_ = json.Unmarshal(raw, &env)
	var args struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(env.FuncArgs, &args)
	return env.FuncName, uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: args.RequestID, InstanceID: instanceID}
}

// drainPresales 与 drainBoard 相同，但额外把 ui.presales.* 的异步回执喂回模型，
// 以便真实按键流程能够等待后台状态落地。
func drainPresales(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	for queue := []tea.Cmd{cmd}; len(queue) > 0; {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		switch msg := c().(type) {
		case nil:
		case tea.BatchMsg:
			for i := len(msg) - 1; i >= 0; i-- {
				queue = append([]tea.Cmd{msg[i]}, queue...)
			}
		case boardLoadMsg, boardApplyMsg, chatMsg, chatMenuMsg,
			presalesStatusMsg, presalesCurrentMsg, presalesPreflightMsg,
			presalesPublishMsg, presalesSelectMsg, presalesRevokeMsg:
			next, more := m.Update(msg)
			*m = *next.(*model)
			if more != nil {
				queue = append(queue, more)
			}
		default:
		}
	}
}
