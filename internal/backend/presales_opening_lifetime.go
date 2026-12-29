package backend

import (
	"context"
	"errors"

	"teda/internal/presales"
)

var errPresalesOpeningInvalidated = errors.New("presales opening material changed")

type presalesOpeningSource struct {
	store, team string
	revision    int
	digest      string
}

type presalesOpeningWatch struct {
	source presalesOpeningSource
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// The caller holds the workspace's presalesWriteLocks lock. The watch owns only
// cancellation. The request handler remains the sole writer of stream events.
func (s *Service) watchPresalesOpening(ctx context.Context, source presalesOpeningSource, cancel context.CancelCauseFunc) *presalesOpeningWatch {
	watch := &presalesOpeningWatch{source: source, ctx: ctx, cancel: cancel}
	if s.presalesOpenings == nil {
		s.presalesOpenings = make(map[*presalesOpeningWatch]struct{})
	}
	s.presalesOpenings[watch] = struct{}{}
	return watch
}

func (s *Service) revokePresalesOpenings(store, team string) {
	for watch := range s.presalesOpenings {
		if watch.source.store == store && (team == "" || watch.source.team == team) {
			watch.cancel(errPresalesOpeningInvalidated)
		}
	}
}

func (s *Service) recheckPublishedPresalesOpenings(store string, storeSvc *presales.LocalStoreService) {
	for watch := range s.presalesOpenings {
		source := watch.source
		if source.store != store || watch.ctx.Err() != nil {
			continue
		}
		current, err := storeSvc.Current(watch.ctx, store, source.team)
		if err != nil || current.Revision != source.revision || current.SourceDigest != source.digest {
			watch.cancel(errPresalesOpeningInvalidated)
		}
	}
}
