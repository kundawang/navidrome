package nativeapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/navidrome/navidrome/core"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/persistence"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// withRoomID builds the chi route context URLParamMiddleware would populate.
func withRoomID(r *http.Request, id string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

var _ = Describe("Listening Room Endpoints", func() {
	var (
		ctx context.Context
		ds  model.DataStore
		svc core.ListeningRooms
		// owner is the user whose queue the room mirrors
		owner model.User
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		ds = persistence.New(db.Db())
		svc = core.NewListeningRoom(ds)
		owner = model.User{ID: "room-owner", UserName: "room-owner"}
		putUsers(ctx, ds, &owner)
		for _, id := range []string{"lr-t1", "lr-t2"} {
			Expect(ds.MediaFile().Put(ctx, &model.MediaFile{
				ID: id, LibraryID: model.DefaultLibraryID, Path: id + ".mp3", Title: id,
			})).To(Succeed())
		}
	})

	ownerCtx := func() context.Context { return request.WithUser(ctx, owner) }

	Describe("createListeningRoom", func() {
		It("creates a room from the owner's queue and returns its guest link id", func() {
			queue := &model.PlayQueue{UserID: owner.ID, Current: 1, Items: model.MediaFiles{
				{ID: "lr-t1"}, {ID: "lr-t2"},
			}}
			Expect(ds.PlayQueue().Store(ctx, queue, "current", "position", "items")).To(Succeed())

			body := `{"description":"road trip","ttlSeconds":3600}`
			req := httptest.NewRequestWithContext(ownerCtx(), http.MethodPost, "/listeningRoom", strings.NewReader(body))
			w := httptest.NewRecorder()
			createListeningRoom(svc)(w, req)

			Expect(w.Code).To(Equal(http.StatusOK))
			var room model.ListeningRoom
			Expect(json.Unmarshal(w.Body.Bytes(), &room)).To(Succeed())
			Expect(room.ID).ToNot(BeEmpty())
			Expect(room.UserID).To(Equal(owner.ID))
			Expect(room.Description).To(Equal("road trip"))
			Expect(room.TrackIDs()).To(Equal([]string{"lr-t1", "lr-t2"}))
			Expect(room.Current).To(Equal(1))
		})

		It("rejects a negative TTL", func() {
			req := httptest.NewRequestWithContext(ownerCtx(), http.MethodPost, "/listeningRoom",
				strings.NewReader(`{"ttlSeconds":-1}`))
			w := httptest.NewRecorder()
			createListeningRoom(svc)(w, req)
			Expect(w.Code).To(Equal(http.StatusBadRequest))
		})
	})

	Describe("listListeningRooms and revokeListeningRoom", func() {
		var roomID string

		BeforeEach(func() {
			room, err := svc.Create(ownerCtx(), "", 0)
			Expect(err).ToNot(HaveOccurred())
			roomID = room.ID
		})

		It("lists the owner's rooms", func() {
			req := httptest.NewRequestWithContext(ownerCtx(), http.MethodGet, "/listeningRoom", nil)
			w := httptest.NewRecorder()
			listListeningRooms(svc)(w, req)

			Expect(w.Code).To(Equal(http.StatusOK))
			var rooms model.ListeningRooms
			Expect(json.Unmarshal(w.Body.Bytes(), &rooms)).To(Succeed())
			Expect(rooms).To(ContainElement(HaveField("ID", roomID)))
		})

		It("revokes a room, after which guest access is gone", func() {
			req := withRoomID(httptest.NewRequestWithContext(ownerCtx(), http.MethodDelete,
				"/listeningRoom/"+roomID, nil), roomID)
			w := httptest.NewRecorder()
			revokeListeningRoom(svc)(w, req)
			Expect(w.Code).To(Equal(http.StatusNoContent))

			_, err := svc.Open(ctx, roomID)
			Expect(err).To(MatchError(model.ErrExpired))
		})

		It("returns 404 when revoking another user's room", func() {
			intruder := model.User{ID: "intruder", UserName: "intruder"}
			putUsers(ctx, ds, &intruder)
			req := withRoomID(httptest.NewRequestWithContext(request.WithUser(ctx, intruder), http.MethodDelete,
				"/listeningRoom/"+roomID, nil), roomID)
			w := httptest.NewRecorder()
			revokeListeningRoom(svc)(w, req)
			Expect(w.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("queue writes publish to rooms", func() {
		It("mirrors queue saves and updates into the owner's room with version bumps", func() {
			room, err := svc.Create(ownerCtx(), "", 0)
			Expect(err).ToNot(HaveOccurred())

			saveReq := httptest.NewRequestWithContext(ownerCtx(), http.MethodPost, "/queue",
				strings.NewReader(`{"ids":["lr-t1","lr-t2"],"current":0,"position":0}`))
			saveW := httptest.NewRecorder()
			saveQueue(ds, svc)(saveW, saveReq)
			Expect(saveW.Code).To(Equal(http.StatusNoContent))

			updated, err := svc.Open(ctx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.TrackIDs()).To(Equal([]string{"lr-t1", "lr-t2"}))
			Expect(updated.QueueVersion).To(Equal(1))

			updateReq := httptest.NewRequestWithContext(ownerCtx(), http.MethodPut, "/queue",
				strings.NewReader(`{"current":1,"position":300}`))
			updateW := httptest.NewRecorder()
			updateQueue(ds, svc)(updateW, updateReq)
			Expect(updateW.Code).To(Equal(http.StatusNoContent))

			afterTrackChange, err := svc.Open(ctx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(afterTrackChange.Current).To(Equal(1))
			Expect(afterTrackChange.QueueVersion).To(Equal(2))
			Expect(afterTrackChange.StateVersion).To(Equal(2))

			seekReq := httptest.NewRequestWithContext(ownerCtx(), http.MethodPut, "/queue",
				strings.NewReader(`{"position":900}`))
			seekW := httptest.NewRecorder()
			updateQueue(ds, svc)(seekW, seekReq)
			Expect(seekW.Code).To(Equal(http.StatusNoContent))

			afterSeek, err := svc.Open(ctx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(afterSeek.Position).To(Equal(int64(900)))
			Expect(afterSeek.QueueVersion).To(Equal(2))
			Expect(afterSeek.StateVersion).To(Equal(3))

			clearReq := httptest.NewRequestWithContext(ownerCtx(), http.MethodDelete, "/queue", nil)
			clearW := httptest.NewRecorder()
			clearQueue(ds, svc)(clearW, clearReq)
			Expect(clearW.Code).To(Equal(http.StatusNoContent))

			afterClear, err := svc.Open(ctx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(afterClear.TrackIDs()).To(BeEmpty())
		})
	})
})
