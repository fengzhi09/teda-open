package tui

import (
	"context"
	"testing"

	"teda/internal/uiprotocol"
)

type suggestWireCaller struct {
	t        *testing.T
	response []byte
}

func (c suggestWireCaller) Call(ctx context.Context, name string, args, out any) error {
	if name != uiprotocol.FuncBoardGet {
		c.t.Fatalf("unexpected function %s", name)
	}
	return uiprotocol.DecodeStrict(c.response, out)
}
