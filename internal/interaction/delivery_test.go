package interaction

import (
	"context"
	"sync"
)

type stubDeliveryValidator struct {
	mu  sync.Mutex
	err error
	fn  func(ctx context.Context, proposal Proposal, inputText string) error
	hit int
}

func (v *stubDeliveryValidator) SetError(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.err = err
}

func (v *stubDeliveryValidator) Calls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.hit
}

func (v *stubDeliveryValidator) ValidateDelivery(ctx context.Context, proposal Proposal, inputText string) error {
	v.mu.Lock()
	v.hit++
	fn := v.fn
	err := v.err
	v.mu.Unlock()
	if fn != nil {
		return fn(ctx, proposal, inputText)
	}
	return err
}
