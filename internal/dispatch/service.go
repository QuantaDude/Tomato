package dispatch

import (
	"context"
	"errors"
)

var ErrNotImplemented = errors.New("dispatch service is not implemented yet")

type Service struct{}

// DispatchReady is the boundary for the queue-driven dispatch workflow.
// Implement candidate ranking and reservation in PostgreSQL transactions here.
func (s *Service) DispatchReady(_ context.Context, _ string) error {
	return ErrNotImplemented
}
