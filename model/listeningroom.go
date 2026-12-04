package model

import (
	"context"
	"time"
)

// ListeningRoom is an expiring, read-only mirror of the owner's play queue.
// Guests reach it through an opaque room id and scoped public tokens, never
// through the owner's account.
type ListeningRoom struct {
	ID           string     `db:"id" json:"id"`
	UserID       string     `db:"user_id,noupdate" json:"userId,omitempty"`
	Description  string     `db:"description" json:"description,omitempty"`
	ExpiresAt    time.Time  `db:"expires_at" json:"expiresAt"`
	Revoked      bool       `db:"revoked" json:"revoked"`
	QueueVersion int        `db:"queue_version" json:"queueVersion"`
	StateVersion int        `db:"state_version" json:"stateVersion"`
	Current      int        `db:"current" json:"current"`
	Position     int64      `db:"position" json:"position"`
	Items        MediaFiles `db:",readonly" json:"tracks,omitempty"`
	CreatedAt    time.Time  `db:"created_at,noupdate" json:"createdAt"`
	UpdatedAt    time.Time  `db:"updated_at" json:"updatedAt"`
}

// ListensInSync reports whether a guest that last observed the given versions
// is still aligned with the room's queue contents and playback state.
func (r ListeningRoom) ListensInSync(queueVersion, stateVersion int) bool {
	return queueVersion == r.QueueVersion && stateVersion == r.StateVersion
}

// TrackIDs returns the queued track ids in queue order.
func (r ListeningRoom) TrackIDs() []string {
	ids := make([]string, 0, len(r.Items))
	for _, mf := range r.Items {
		ids = append(ids, mf.ID)
	}
	return ids
}

type ListeningRooms []ListeningRoom

type ListeningRoomRepository interface {
	Save(ctx context.Context, room *ListeningRoom) error
	Get(ctx context.Context, id string) (*ListeningRoom, error)
	GetAllByUser(ctx context.Context, userID string) (ListeningRooms, error)
	Delete(ctx context.Context, id string) error
}
