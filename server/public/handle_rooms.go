package public

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"

	"github.com/navidrome/navidrome/consts"
	"github.com/navidrome/navidrome/core"
	"github.com/navidrome/navidrome/core/auth"
	"github.com/navidrome/navidrome/core/publicurl"
	streampkg "github.com/navidrome/navidrome/core/stream"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/utils/req"
)

// roomView is the full guest payload: the queue snapshot plus a scoped stream
// capability per track, so the guest never needs another user's credentials.
type roomView struct {
	core.RoomState
	ExpiresAt string            `json:"expiresAt"`
	Streams   map[string]string `json:"streams"`
}

// handleRoom serves the read-only room snapshot. The opaque room id is the only
// credential; expiry and revocation are re-checked on every request.
func (pub *Router) handleRoom(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	roomID, err := req.Params(r).String(":id")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	room, err := pub.listeningRooms.Open(ctx, roomID)
	if err != nil {
		checkShareError(ctx, w, err, roomID)
		return
	}
	view, err := pub.roomView(r, room)
	if err != nil {
		log.Error(ctx, "Error building listening room view", "room", roomID, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeRoomResponse(w, r, view)
}

// handleRoomEvents streams queue snapshots as Server-Sent Events. Closing the
// connection (a guest leaving) only unsubscribes this listener; the owner's room
// and queue are untouched.
func (pub *Router) handleRoomEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	roomID, err := req.Params(r).String(":id")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Open gates the stream: unknown, expired and revoked rooms never reach SSE setup.
	if _, err := pub.listeningRooms.Open(ctx, roomID); err != nil {
		checkShareError(ctx, w, err, roomID)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	listener := pub.listeningRooms.Subscribe(ctx, roomID)
	defer listener.Close()

	// The pump's first snapshot is immediate, so a reconnecting guest becomes
	// consistent without any write happening during the new connection.
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-listener.Updates():
			if !ok {
				// Room expired or was revoked: end the stream so the client stops.
				return
			}
		}
		room, err := pub.listeningRooms.Open(ctx, roomID)
		if err != nil {
			return
		}
		view, err := pub.roomView(r, room)
		if err != nil {
			log.Error(ctx, "Error building listening room view", "room", roomID, err)
			return
		}
		if !writeSSE(w, view) {
			return
		}
		flusher.Flush()
	}
}

// handleRoomStream serves one queued track. The signed token only names a room and
// a track id; the handler re-verifies the room is live and the track is still a
// member of the room's queue, so the link cannot reach the owner's wider library.
func (pub *Router) handleRoomStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token, err := req.Params(r).String(":id")
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	claims, err := auth.ValidatePublic(token)
	if err != nil || claims.RoomID == "" || claims.ID == "" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	room, err := pub.listeningRooms.Open(ctx, claims.RoomID)
	if err != nil {
		checkShareError(ctx, w, err, claims.RoomID)
		return
	}
	if !roomContainsTrack(room, claims.ID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	owner, err := pub.ds.User().Get(ctx, room.UserID)
	if err != nil {
		log.Error(ctx, "Error retrieving listening room owner", "room", room.ID, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	mf, err := pub.ds.MediaFile().Get(ctx, claims.ID)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
		} else {
			log.Error(ctx, "Error retrieving media file for room stream", "id", claims.ID, err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}
	// 404 rather than 403 so the response doesn't reveal whether the id exists.
	if !owner.HasLibraryAccess(mf.LibraryID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	streamReq := pub.decider.ResolveRequest(ctx, mf, claims.Format, claims.BitRate, 0)
	audio, err := pub.streamer.NewStream(ctx, mf, streamReq)
	if err != nil {
		if errors.Is(err, streampkg.ErrTooManyTranscodes) {
			w.Header().Set("Retry-After", strconv.Itoa(streampkg.RetryAfterSeconds))
			http.Error(w, "too many concurrent transcodes, please retry shortly", http.StatusTooManyRequests)
			return
		}
		log.Error(ctx, "Error starting room stream", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer func() {
		if err := audio.Close(); err != nil && log.IsGreaterOrEqualTo(log.LevelDebug) {
			log.Error(ctx, "Error closing room stream", "id", claims.ID, err)
		}
	}()

	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := audio.Serve(ctx, w, r); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (pub *Router) roomView(r *http.Request, room *model.ListeningRoom) (roomView, error) {
	state := core.RoomState{
		RoomID:       room.ID,
		QueueVersion: room.QueueVersion,
		StateVersion: room.StateVersion,
		Current:      room.Current,
		Position:     room.Position,
		TrackIDs:     room.TrackIDs(),
	}
	view := roomView{
		RoomState: state,
		ExpiresAt: room.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		Streams:   map[string]string{},
	}
	for _, id := range room.TrackIDs() {
		token, err := pub.listeningRooms.TrackToken(room, id)
		if err != nil {
			return roomView{}, err
		}
		view.Streams[id] = publicurl.PublicURL(r.Context(), path.Join(consts.URLPathPublic, "r", "s", token), nil)
	}
	return view, nil
}

func roomContainsTrack(room *model.ListeningRoom, mediaFileID string) bool {
	for _, mf := range room.Items {
		if mf.ID == mediaFileID {
			return true
		}
	}
	return false
}

func writeRoomResponse(w http.ResponseWriter, r *http.Request, view roomView) {
	data, err := json.Marshal(view)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func writeSSE(w http.ResponseWriter, view roomView) bool {
	data, err := json.Marshal(view)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: room\ndata: %s\n\n", data); err != nil {
		return false
	}
	return true
}
