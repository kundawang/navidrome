package public

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/jwtauth/v5"
	"github.com/navidrome/navidrome/core"
	"github.com/navidrome/navidrome/core/auth"
	"github.com/navidrome/navidrome/core/stream"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/persistence"
	"github.com/navidrome/navidrome/persistence/persistencetest"
	"github.com/navidrome/navidrome/server"
	"github.com/navidrome/navidrome/tests"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Listening Room Public Endpoints", func() {
	var (
		ctx      context.Context
		ds       model.DataStore
		streamer *mockStreamer
		pub      *Router
		rooms    core.ListeningRooms
		owner    model.User
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		auth.PublicTokenAuth = jwtauth.New("HS256", []byte("test-secret"), nil)
		ds = persistence.New(db.Db())
		streamer = &mockStreamer{
			newStream: func(mf *model.MediaFile) *stream.Stream {
				return stream.NewStream(mf, "mp3", 0, io.NopCloser(strings.NewReader("audio-bytes")))
			},
		}
		rooms = core.NewListeningRoom(ds)
		pub = &Router{
			ds:             ds,
			streamer:       streamer,
			decider:        stream.NewTranscodeDecider(ds, tests.NewMockFFmpeg("")),
			listeningRooms: rooms,
		}

		owner = model.User{ID: "room-owner", UserName: "room-owner"}
		Expect(ds.User().Put(ctx, &owner)).To(Succeed())
		persistencetest.PutMediaFiles(ctx, ds,
			model.MediaFile{ID: "r-t1", Title: "Room Track 1"},
			model.MediaFile{ID: "r-t2", Title: "Room Track 2"},
			model.MediaFile{ID: "r-other", Title: "Outside The Room"},
		)
	})

	createRoom := func() *model.ListeningRoom {
		GinkgoHelper()
		ownerCtx := request.WithUser(ctx, owner)
		Expect(ds.PlayQueue().Store(ownerCtx, &model.PlayQueue{
			UserID: owner.ID, Current: 0,
			Items: model.MediaFiles{{ID: "r-t1"}, {ID: "r-t2"}},
		}, "current", "position", "items")).To(Succeed())
		room, err := rooms.Create(ownerCtx, "party", time.Hour)
		Expect(err).ToNot(HaveOccurred())
		return room
	}

	// routed builds a request the way the public router does: chi route context plus
	// URLParamsMiddleware, which exposes :id through req.Params.
	routed := func(target, id string) *http.Request {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", id)
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
		server.URLParamsMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { r = req })).
			ServeHTTP(httptest.NewRecorder(), r)
		return r
	}

	roomRequest := func(roomID string) *http.Request {
		return routed("/share/r/"+roomID, roomID)
	}

	Describe("handleRoom", func() {
		It("returns the read-only snapshot with scoped stream links and no owner credentials", func() {
			room := createRoom()
			w := httptest.NewRecorder()
			pub.handleRoom(w, roomRequest(room.ID))

			Expect(w.Code).To(Equal(http.StatusOK))
			body := w.Body.String()
			Expect(body).To(ContainSubstring(room.ID))
			Expect(body).To(ContainSubstring(`"queueVersion":0`))
			Expect(body).To(ContainSubstring("r-t1"))
			Expect(body).ToNot(ContainSubstring(owner.ID))

			var view roomView
			Expect(json.Unmarshal([]byte(body), &view)).To(Succeed())
			Expect(view.TrackIDs).To(Equal([]string{"r-t1", "r-t2"}))
			Expect(view.Streams).To(HaveLen(2))
			Expect(view.Streams["r-t1"]).To(ContainSubstring("/share/r/s/"))
		})

		It("returns 404 for an unknown room id", func() {
			w := httptest.NewRecorder()
			pub.handleRoom(w, roomRequest("nope"))
			Expect(w.Code).To(Equal(http.StatusNotFound))
		})

		It("returns 410 once the room is revoked", func() {
			room := createRoom()
			Expect(rooms.Revoke(request.WithUser(ctx, owner), room.ID)).To(Succeed())

			w := httptest.NewRecorder()
			pub.handleRoom(w, roomRequest(room.ID))
			Expect(w.Code).To(Equal(http.StatusGone))
		})
	})

	Describe("handleRoomStream", func() {
		streamRequest := func(token string) *httptest.ResponseRecorder {
			r := routed("/share/r/s/"+token, token)
			w := httptest.NewRecorder()
			pub.handleRoomStream(w, r)
			return w
		}

		It("streams a track that belongs to the room", func() {
			room := createRoom()
			token, err := rooms.TrackToken(room, "r-t1")
			Expect(err).ToNot(HaveOccurred())

			w := streamRequest(token)
			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(streamer.called).To(BeTrue())
		})

		It("rejects a track that is not part of the room without touching the streamer", func() {
			room := createRoom()
			token, err := auth.CreateExpiringPublicToken(time.Now().Add(time.Hour), auth.Claims{
				ID: "r-other", RoomID: room.ID,
			})
			Expect(err).ToNot(HaveOccurred())

			w := streamRequest(token)
			Expect(w.Code).To(Equal(http.StatusNotFound))
			Expect(streamer.called).To(BeFalse())
		})

		It("rejects a token minted for a different, nonexistent room", func() {
			token, err := auth.CreateExpiringPublicToken(time.Now().Add(time.Hour), auth.Claims{
				ID: "r-t1", RoomID: "ghost-room",
			})
			Expect(err).ToNot(HaveOccurred())

			w := streamRequest(token)
			Expect(w.Code).To(Equal(http.StatusNotFound))
		})

		It("stops streaming after the room is revoked", func() {
			room := createRoom()
			token, err := rooms.TrackToken(room, "r-t1")
			Expect(err).ToNot(HaveOccurred())
			Expect(rooms.Revoke(request.WithUser(ctx, owner), room.ID)).To(Succeed())

			w := streamRequest(token)
			Expect(w.Code).To(Equal(http.StatusGone))
			Expect(streamer.called).To(BeFalse())
		})

		It("rejects an expired token", func() {
			room := createRoom()
			token, err := auth.CreateExpiringPublicToken(time.Now().Add(-time.Hour), auth.Claims{
				ID: "r-t1", RoomID: room.ID,
			})
			Expect(err).ToNot(HaveOccurred())

			w := streamRequest(token)
			Expect(w.Code).To(Equal(http.StatusBadRequest))
		})

		It("rejects a token without a room claim", func() {
			token, err := auth.CreateExpiringPublicToken(time.Now().Add(time.Hour), auth.Claims{ID: "r-t1"})
			Expect(err).ToNot(HaveOccurred())

			w := streamRequest(token)
			Expect(w.Code).To(Equal(http.StatusBadRequest))
		})
	})

	Describe("handleRoomEvents", func() {
		It("pushes an initial snapshot and ends immediately when the room is revoked", func() {
			room := createRoom()
			eventCtx, cancel := context.WithCancel(ctx)

			w := newSSERecorder()
			requestDone := make(chan struct{})
			go func() {
				defer close(requestDone)
				r := routed("/share/r/"+room.ID+"/events", room.ID)
				pub.handleRoomEvents(w, r.WithContext(eventCtx))
			}()

			Eventually(w.bodyString).Should(ContainSubstring("event: room"))
			Expect(w.bodyString()).To(ContainSubstring(room.ID))

			Expect(rooms.Revoke(request.WithUser(ctx, owner), room.ID)).To(Succeed())
			Eventually(requestDone).Should(BeClosed())
			cancel()

			// The owner's queue is still intact after the guest's stream was torn down.
			pq, err := ds.PlayQueue().Retrieve(ctx, owner.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(pq.Items).To(HaveLen(2))
		})

		It("rejects an unknown room before opening the event stream", func() {
			w := newSSERecorder()
			pub.handleRoomEvents(w, routed("/share/r/nope/events", "nope"))
			Expect(w.Code).To(Equal(http.StatusNotFound))
		})
	})
})

// sseRecorder is a ResponseRecorder that also implements http.Flusher, which the
// standard httptest recorder lacks.
type sseRecorder struct {
	mu     sync.Mutex
	header http.Header
	body   bytes.Buffer
	Code   int
}

func newSSERecorder() *sseRecorder {
	return &sseRecorder{header: http.Header{}, Code: http.StatusOK}
}

func (s *sseRecorder) Header() http.Header { return s.header }
func (s *sseRecorder) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body.Write(b)
}
func (s *sseRecorder) WriteHeader(code int) { s.Code = code }
func (s *sseRecorder) Flush()               {}
func (s *sseRecorder) bodyString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body.String()
}
