// Package core listening rooms: an expiring, read-only mirror of a user's play queue
// that guests subscribe to through an opaque, scoped link.
package core

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/navidrome/navidrome/core/auth"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/utils/nanoid"
	"github.com/navidrome/navidrome/utils/singleton"
)

// RoomState is the playback snapshot guests need to stay in sync with the owner.
type RoomState struct {
	RoomID       string   `json:"roomId"`
	QueueVersion int      `json:"queueVersion"`
	StateVersion int      `json:"stateVersion"`
	Current      int      `json:"current"`
	Position     int64    `json:"position"`
	TrackIDs     []string `json:"trackIds"`
}

// Listener receives room snapshots while it stays subscribed; Close unsubscribes.
type Listener interface {
	Updates() <-chan RoomState
	Close()
}

type ListeningRooms interface {
	// Create opens a room mirroring the owner's current play queue.
	Create(ctx context.Context, description string, ttl time.Duration) (*model.ListeningRoom, error)
	// List returns the caller's own rooms.
	List(ctx context.Context) (model.ListeningRooms, error)
	// Revoke stops every new guest access to one of the caller's rooms.
	Revoke(ctx context.Context, roomID string) error
	// Open authenticates a guest request, rejecting unknown, expired or revoked rooms.
	Open(ctx context.Context, roomID string) (*model.ListeningRoom, error)
	// Subscribe streams snapshots until the room closes or the context is cancelled.
	Subscribe(ctx context.Context, roomID string) Listener
	// Publish updates a room from the owner's play queue. The queue version bumps only when
	// the track list or current index changes; other updates bump the state version.
	Publish(ctx context.Context, pq *model.PlayQueue) error
	// TrackToken mints a scoped, expiring capability for one queued track.
	TrackToken(room *model.ListeningRoom, trackID string) (string, error)
}

// roomTTL is how long an unrenewed room link stays valid.
const roomTTL = 24 * time.Hour

// pollInterval bounds how stale a guest's view can be without keeping a goroutine per write.
const pollInterval = time.Second

const roomIDAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
const roomIDSize = 12

type roomListener struct {
	roomID string
	ch     chan RoomState
	hub    *roomHub
	once   sync.Once
}

func (l *roomListener) Updates() <-chan RoomState { return l.ch }
func (l *roomListener) Close()                    { l.once.Do(func() { l.hub.unsubscribe(l) }) }

type roomHub struct {
	mu        sync.Mutex
	listeners map[*roomListener]struct{}
}

func newRoomHub() *roomHub {
	return &roomHub{listeners: map[*roomListener]struct{}{}}
}

func (h *roomHub) subscribe(l *roomListener) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listeners[l] = struct{}{}
}

func (h *roomHub) unsubscribe(l *roomListener) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.listeners[l]; ok {
		delete(h.listeners, l)
		close(l.ch)
	}
}

// dispatch sends a snapshot to the room's listeners, dropping updates for a slow consumer
// rather than blocking the owner's queue write.
func (h *roomHub) dispatch(state RoomState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for l := range h.listeners {
		if l.roomID != state.RoomID {
			continue
		}
		select {
		case l.ch <- state:
		default:
		}
	}
}

func (h *roomHub) closeRoom(roomID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for l := range h.listeners {
		if l.roomID != roomID {
			continue
		}
		delete(h.listeners, l)
		close(l.ch)
	}
}

type listeningRoomService struct {
	ds           model.DataStore
	now          func() time.Time
	hub          *roomHub
	pollInterval time.Duration
}

// NewListeningRoom returns the process-wide service so the native and public
// routers share the same in-memory subscription hub.
func NewListeningRoom(ds model.DataStore) ListeningRooms {
	return singleton.GetInstance(func() *listeningRoomService {
		return newListeningRoomService(ds)
	})
}

// newListeningRoomService builds an isolated service, used by tests that need a
// controllable clock and a fresh hub.
func newListeningRoomService(ds model.DataStore) *listeningRoomService {
	return &listeningRoomService{ds: ds, now: time.Now, hub: newRoomHub(), pollInterval: pollInterval}
}

func (s *listeningRoomService) Create(ctx context.Context, description string, ttl time.Duration) (*model.ListeningRoom, error) {
	if ttl <= 0 {
		ttl = roomTTL
	}
	user, ok := request.UserFrom(ctx)
	if !ok {
		return nil, model.ErrNotAuthorized
	}

	room := &model.ListeningRoom{
		UserID:      user.ID,
		Description: description,
		ExpiresAt:   s.now().Add(ttl),
	}

	pq, err := s.ds.PlayQueue().Retrieve(ctx, user.ID)
	switch {
	case errors.Is(err, model.ErrNotFound):
	case err != nil:
		return nil, err
	default:
		room.Items = pq.Items
		room.Current = clampCurrent(pq.Current, len(pq.Items))
		room.Position = pq.Position
	}

	id, err := s.newID(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	room.ID = id
	room.CreatedAt = now
	room.UpdatedAt = now
	if err := s.ds.ListeningRoom().Save(ctx, room); err != nil {
		return nil, err
	}

	// Return the room with hydrated tracks, like GET /queue does.
	return s.ds.ListeningRoom().Get(ctx, id)
}

func (s *listeningRoomService) List(ctx context.Context) (model.ListeningRooms, error) {
	user, ok := request.UserFrom(ctx)
	if !ok {
		return nil, model.ErrNotAuthorized
	}
	rooms, err := s.ds.ListeningRoom().GetAllByUser(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	active := rooms[:0]
	for _, room := range rooms {
		if !room.Revoked && room.ExpiresAt.After(now) {
			active = append(active, room)
		}
	}
	return active, nil
}

func (s *listeningRoomService) Revoke(ctx context.Context, roomID string) error {
	room, err := s.Owned(ctx, roomID)
	if err != nil {
		return err
	}
	room.Revoked = true
	room.UpdatedAt = s.now()
	if err := s.ds.ListeningRoom().Save(ctx, room); err != nil {
		return err
	}
	s.hub.closeRoom(roomID)
	return nil
}

// Owned returns one of the caller's rooms, so a guest or another user cannot manage it.
func (s *listeningRoomService) Owned(ctx context.Context, roomID string) (*model.ListeningRoom, error) {
	user, ok := request.UserFrom(ctx)
	if !ok {
		return nil, model.ErrNotAuthorized
	}
	room, err := s.ds.ListeningRoom().Get(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room.UserID != user.ID {
		return nil, model.ErrNotFound
	}
	return room, nil
}

// Open is the guest-side entry point: the opaque id is the capability, but revocation
// and expiry are still enforced on every request.
func (s *listeningRoomService) Open(ctx context.Context, roomID string) (*model.ListeningRoom, error) {
	room, err := s.ds.ListeningRoom().Get(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room.Revoked || !room.ExpiresAt.After(s.now()) {
		return nil, model.ErrExpired
	}
	return room, nil
}

func (s *listeningRoomService) Subscribe(ctx context.Context, roomID string) Listener {
	l := &roomListener{roomID: roomID, ch: make(chan RoomState, 1), hub: s.hub}
	s.hub.subscribe(l)
	go s.pump(ctx, l)
	return l
}

// pump polls the room so reconnecting guests always learn the current versions even when
// no write happened while they were away, and stops the stream once the room closes.
func (s *listeningRoomService) pump(ctx context.Context, l *roomListener) {
	defer l.Close()

	var lastQueueVersion, lastStateVersion int
	first := true
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	emit := func() bool {
		room, err := s.Open(ctx, l.roomID)
		if err != nil {
			return false
		}
		state := s.stateOf(room)
		if first || state.QueueVersion != lastQueueVersion || state.StateVersion != lastStateVersion {
			select {
			case l.ch <- state:
				lastQueueVersion, lastStateVersion = state.QueueVersion, state.StateVersion
			case <-ctx.Done():
				return false
			default:
				// A full channel means the consumer still has a newer or equal snapshot
				// queued; track it so this version isn't retried on every tick.
				lastQueueVersion, lastStateVersion = state.QueueVersion, state.StateVersion
			}
			first = false
		}
		return true
	}

	if !emit() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !emit() {
				return
			}
		}
	}
}

func (s *listeningRoomService) Publish(ctx context.Context, pq *model.PlayQueue) error {
	if pq == nil || pq.UserID == "" {
		return nil
	}
	rooms, err := s.ds.ListeningRoom().GetAllByUser(ctx, pq.UserID)
	if err != nil {
		return err
	}
	now := s.now()
	for i := range rooms {
		room := &rooms[i]
		if room.Revoked || !room.ExpiresAt.After(now) {
			continue
		}
		next := *room
		next.Items = pq.Items
		next.Current = clampCurrent(pq.Current, len(next.Items))
		next.Position = pq.Position
		next.UpdatedAt = now

		queueChanged := !sameTracks(room.TrackIDs(), next.TrackIDs()) ||
			(len(next.Items) > 0 && room.Current != next.Current)
		switch {
		case queueChanged:
			next.QueueVersion++
			next.StateVersion++
		case room.Position != next.Position:
			next.StateVersion++
		default:
			continue
		}
		if err := s.ds.ListeningRoom().Save(ctx, &next); err != nil {
			log.Error(ctx, "Could not update listening room from play queue", "room", room.ID, err)
			continue
		}
		s.hub.dispatch(s.stateOf(&next))
	}
	return nil
}

func (s *listeningRoomService) stateOf(room *model.ListeningRoom) RoomState {
	return RoomState{
		RoomID:       room.ID,
		QueueVersion: room.QueueVersion,
		StateVersion: room.StateVersion,
		Current:      room.Current,
		Position:     room.Position,
		TrackIDs:     room.TrackIDs(),
	}
}

// TrackToken mints a scoped, expiring capability for one queued track. It carries no
// user identity; the stream handler still re-checks the room and the track's membership.
func (s *listeningRoomService) TrackToken(room *model.ListeningRoom, trackID string) (string, error) {
	return auth.CreateExpiringPublicToken(room.ExpiresAt, auth.Claims{
		ID:     trackID,
		RoomID: room.ID,
	})
}

func (s *listeningRoomService) newID(ctx context.Context) (string, error) {
	for range 3 {
		id, err := nanoid.Generate(roomIDAlphabet, roomIDSize)
		if err != nil {
			return "", err
		}
		_, err = s.ds.ListeningRoom().Get(ctx, id)
		if errors.Is(err, model.ErrNotFound) {
			return id, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not allocate a unique listening room id")
}

func sameTracks(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// clampCurrent keeps the stored index inside the queue the guest sees, including the empty case.
func clampCurrent(current, length int) int {
	if current < 0 || length == 0 || current >= length {
		return 0
	}
	return current
}
