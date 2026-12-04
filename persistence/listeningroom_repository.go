package persistence

import (
	"context"
	"strings"
	"time"

	. "github.com/navidrome/navidrome/db/sqlb"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
)

type listeningRoomRepository struct {
	sqlRepository
	mediaFile model.MediaFileRepository
}

func newListeningRoomRepository(db DBTX, mediaFile model.MediaFileRepository) model.ListeningRoomRepository {
	return &listeningRoomRepository{
		newRepository[model.ListeningRoom](db, "listening_room", tableConfig{}),
		mediaFile,
	}
}

type listeningRoomRow struct {
	ID           string    `db:"id"`
	UserID       string    `db:"user_id"`
	Description  string    `db:"description"`
	ExpiresAt    time.Time `db:"expires_at"`
	Revoked      bool      `db:"revoked"`
	QueueVersion int       `db:"queue_version"`
	StateVersion int       `db:"state_version"`
	Current      int       `db:"current"`
	Position     int64     `db:"position"`
	Items        string    `db:"items"`
	UpdatedAt    time.Time `db:"updated_at"`
	CreatedAt    time.Time `db:"created_at"`
}

func (r *listeningRoomRepository) Save(ctx context.Context, room *model.ListeningRoom) error {
	row := r.toRow(room)
	_, err := r.put(ctx, row.ID, &row)
	return err
}

func (r *listeningRoomRepository) Get(ctx context.Context, id string) (*model.ListeningRoom, error) {
	sel := r.newSelect(ctx).Columns("*").Where(Eq{"id": id})
	row, err := r.queryOne[listeningRoomRow](ctx, sel)
	if err != nil {
		return nil, err
	}
	room := r.toModel(&row)
	room.Items, err = r.loadTracks(ctx, room.Items)
	if err != nil {
		return nil, err
	}
	return &room, nil
}

func (r *listeningRoomRepository) GetAllByUser(ctx context.Context, userID string) (model.ListeningRooms, error) {
	sel := r.newSelect(ctx).Columns("*").Where(Eq{"user_id": userID}).OrderBy("created_at desc")
	rows, err := r.queryAll[[]listeningRoomRow](ctx, sel)
	if err != nil {
		return nil, err
	}
	rooms := make(model.ListeningRooms, 0, len(rows))
	for i := range rows {
		room := r.toModel(&rows[i])
		room.Items, err = r.loadTracks(ctx, room.Items)
		if err != nil {
			log.Warn(ctx, "Could not load listening room tracks", "room", room.ID, err)
		}
		rooms = append(rooms, room)
	}
	return rooms, nil
}

func (r *listeningRoomRepository) Delete(ctx context.Context, id string) error {
	return r.delete(ctx, Eq{"id": id})
}

func (r *listeningRoomRepository) toRow(room *model.ListeningRoom) listeningRoomRow {
	ids := make([]string, 0, len(room.Items))
	for _, mf := range room.Items {
		ids = append(ids, mf.ID)
	}
	return listeningRoomRow{
		ID:           room.ID,
		UserID:       room.UserID,
		Description:  room.Description,
		ExpiresAt:    room.ExpiresAt,
		Revoked:      room.Revoked,
		QueueVersion: room.QueueVersion,
		StateVersion: room.StateVersion,
		Current:      room.Current,
		Position:     room.Position,
		Items:        strings.Join(ids, ","),
		UpdatedAt:    room.UpdatedAt,
		CreatedAt:    room.CreatedAt,
	}
}

func (r *listeningRoomRepository) toModel(row *listeningRoomRow) model.ListeningRoom {
	room := model.ListeningRoom{
		ID:           row.ID,
		UserID:       row.UserID,
		Description:  row.Description,
		ExpiresAt:    row.ExpiresAt,
		Revoked:      row.Revoked,
		QueueVersion: row.QueueVersion,
		StateVersion: row.StateVersion,
		Current:      row.Current,
		Position:     row.Position,
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
	room.Items = r.itemIDs(row)
	return room
}

func (r *listeningRoomRepository) itemIDs(row *listeningRoomRow) model.MediaFiles {
	var ids model.MediaFiles
	for id := range strings.SplitSeq(row.Items, ",") {
		if id != "" {
			ids = append(ids, model.MediaFile{ID: id})
		}
	}
	return ids
}

// loadTracks resolves track ids in the same order, dropping ids that no longer exist.
func (r *listeningRoomRepository) loadTracks(ctx context.Context, tracks model.MediaFiles) (model.MediaFiles, error) {
	if len(tracks) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(tracks))
	for _, t := range tracks {
		ids = append(ids, t.ID)
	}
	loaded, err := r.mediaFile.GetAll(ctx, model.QueryOptions{Filters: Eq{"media_file.id": ids}})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]model.MediaFile, len(loaded))
	for _, mf := range loaded {
		byID[mf.ID] = mf
	}
	result := make(model.MediaFiles, 0, len(ids))
	for _, id := range ids {
		if mf, ok := byID[id]; ok {
			result = append(result, mf)
		}
	}
	return result, nil
}

var _ model.ListeningRoomRepository = (*listeningRoomRepository)(nil)
