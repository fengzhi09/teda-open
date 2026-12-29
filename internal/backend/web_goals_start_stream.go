package backend

import (
	"context"
	"encoding/json"
	"net/http"

	"teda/internal/uiprotocol"
)

type webGoalStartStream struct {
	w       http.ResponseWriter
	cancel  context.CancelFunc
	started bool
	watch   *presalesOpeningWatch
}

func (s *webGoalStartStream) stopWatching(svc *Service) {
	if s.watch == nil {
		return
	}
	unlock := presalesWriteLocks.lock(svc.boardWorkspaceID())
	defer unlock()
	delete(svc.presalesOpenings, s.watch)
	s.watch = nil
}

func (s *webGoalStartStream) open(opening uiprotocol.GoalsStartOpening) {
	if s.started {
		return
	}
	s.started = true
	setWebNoCacheHeaders(s.w)
	s.w.Header().Add("Vary", "Accept")
	s.w.Header().Set("Content-Type", uiprotocol.GoalsStartStreamMediaType)
	s.write(uiprotocol.GoalsStartOpeningEvent{Type: uiprotocol.GoalsStartEventOpening, GoalsStartOpening: opening})
}

func (s *webGoalStartStream) fail(instance, request string, prob *uiprotocol.Problem) {
	s.write(uiprotocol.GoalsStartErrorEvent{
		Type:  uiprotocol.GoalsStartEventError,
		Error: uiprotocol.ErrorResponse{APIVersion: uiprotocol.APIVersion, InstanceID: instance, RequestID: request, Error: *prob},
	})
}

func (s *webGoalStartStream) write(event any) {
	if err := json.NewEncoder(s.w).Encode(event); err != nil {
		s.cancel()
		return
	}
	if err := http.NewResponseController(s.w).Flush(); err != nil {
		s.cancel()
	}
}
