package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"github.com/caelis-labs/acp-go-sdk"
	"io"
	"testing"
	"time"
)

// agent 以标准形状关闭流或回错协议版本时，initialize 以本包的结束状态失败。
func TestInitializeRejectsWrongProtocolVersion(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		want         error
	}{
		{"wrong major", `{"protocolVersion":2,"agentCapabilities":{}}`, ErrProtocol},
		{"rpc error", "", nil},
	} {
		reqR, reqW := io.Pipe()
		inR, inW := io.Pipe()
		idx := newSubagentIndex(0)
		conn, err := newACPConn(&policyClient{broker: &permissionBroker{subagents: idx}, proj: &projector{subagents: idx}, ext: mustExtensions(t, nil)}, reqW, inR,
			Config{FrameLimit: 1 << 20, TotalByteLimit: 1 << 20, MaxConcurrentRequests: 4})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			line, err := bufio.NewReader(reqR).ReadString('\n')
			if err != nil {
				return
			}
			var req struct {
				ID int `json:"id"`
			}
			if json.Unmarshal([]byte(line), &req) != nil {
				return
			}
			var reply map[string]any
			if tc.result == "" {
				reply = map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32603, "message": "boom"}}
			} else {
				reply = map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(tc.result)}
			}
			data, _ := json.Marshal(reply)
			_, _ = io.WriteString(inW, string(data)+"\n")
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err = conn.initialize(ctx)
		cancel()
		_ = inW.Close()
		_ = reqR.Close()
		_ = conn.close()
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Fatalf("%s: initialize err = %v, want %v", tc.name, err, tc.want)
		}
		if tc.want == nil {
			var rpcErr *acp.RequestError
			if !errors.As(err, &rpcErr) || rpcErr.Code != -32603 {
				t.Fatalf("%s: initialize err = %v, want rpc -32603", tc.name, err)
			}
		}
	}
}
