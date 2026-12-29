package tui

import (
	"teda/internal/uiprotocol"
)

type cancelFake struct {
	*queueFake
	cancelStage     string
	cancelErr       string
	getStages       []string
	cancelCallCount int
	lastCancelArgs  uiprotocol.ChatCancelArgs
}

func (cf *cancelFake) routes() map[string]route {
	r := cf.queueFake.routes()
	origGet := r[uiprotocol.FuncChatGet]
	r[uiprotocol.FuncChatGet] = func(args map[string]any, base uiprotocol.Base) any {
		if len(cf.getStages) > 0 {
			cf.getStage = cf.getStages[0]
			cf.getStages = cf.getStages[1:]
		}
		return origGet(args, base)
	}
	r[uiprotocol.FuncChatCancel] = func(args map[string]any, base uiprotocol.Base) any {
		cf.cancelCallCount++
		req := uiprotocol.ChatCancelArgs{
			ConversationRef:           asString(args["conversation_ref"]),
			CommandID:                 asString(args["command_id"]),
			ExpectedBackendInstanceID: asString(args["expected_backend_instance_id"]),
		}
		cf.lastCancelArgs = req
		cf.cancels = append(cf.cancels, req)
		if cf.cancelErr != "" {
			return &uiprotocol.Problem{Code: uiprotocol.CodeDependencyUnavailable, Message: cf.cancelErr}
		}
		return uiprotocol.ChatOut{
			Base:            base,
			ConversationRef: req.ConversationRef,
			AgentRef:        "mcode",
			Stage:           cf.cancelStage,
			LastCommandID:   req.CommandID,
			Entries:         append([]uiprotocol.ChatEntry(nil), cf.entries...),
		}
	}
	return r
}
