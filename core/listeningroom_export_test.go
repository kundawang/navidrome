package core

import (
	"time"

	"github.com/navidrome/navidrome/model"
)

// SetClock freezes or controls the service clock in tests, matching the apiauth pattern.
func (s *listeningRoomService) SetClock(now func() time.Time) { s.now = now }

// NewTestListeningRoom builds an isolated service with a controllable clock and a
// short poll interval so subscription updates are observed quickly.
func NewTestListeningRoom(ds model.DataStore, now func() time.Time) *listeningRoomService {
	s := newListeningRoomService(ds)
	s.SetClock(now)
	s.pollInterval = 10 * time.Millisecond
	return s
}
