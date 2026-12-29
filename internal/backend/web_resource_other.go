//go:build !linux

package backend

import (
	"context"
	"errors"
	"os"
)

func (s *Service) openWebResource(string) (*os.File, error) {
	return nil, errors.New("resource access unavailable")
}
func openHostResource(context.Context, string) error { return errors.New("desktop unavailable") }

func hostResourceAvailable() bool { return false }
