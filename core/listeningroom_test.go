package core

import (
	"context"
	"time"

	"github.com/go-chi/jwtauth/v5"
	"github.com/navidrome/navidrome/core/auth"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/persistence"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ListeningRoom", func() {
	var (
		ds       model.DataStore
		svc      *listeningRoomService
		ctx      context.Context
		now      time.Time
		owner    model.User
		other    model.User
		guestCtx context.Context
	)

	seedTracks := func(ids ...string) {
		GinkgoHelper()
		for _, id := range ids {
			Expect(ds.MediaFile().Put(ctx, &model.MediaFile{
				ID: id, LibraryID: model.DefaultLibraryID, Path: id + ".mp3", Title: id,
			})).To(Succeed())
		}
	}

	ownerQueue := func(ids []string, current int, position int64) *model.PlayQueue {
		items := make(model.MediaFiles, 0, len(ids))
		for _, id := range ids {
			items = append(items, model.MediaFile{ID: id})
		}
		return &model.PlayQueue{UserID: owner.ID, Items: items, Current: current, Position: position}
	}

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		ds = persistence.New(db.Db())
		now = time.Now().UTC().Truncate(time.Second)
		svc = NewTestListeningRoom(ds, func() time.Time { return now })
		auth.PublicTokenAuth = jwtauth.New("HS256", []byte("test-secret"), nil)

		owner = model.User{ID: "owner-1", UserName: "owner-1"}
		other = model.User{ID: "other-1", UserName: "other-1"}
		Expect(ds.User().Put(ctx, &owner)).To(Succeed())
		Expect(ds.User().Put(ctx, &other)).To(Succeed())
		seedTracks("t1", "t2", "t3")
		ctx = request.WithUser(ctx, owner)
		guestCtx = ctx
	})

	Describe("Create", func() {
		It("mirrors the owner's current queue and freezes the given expiry", func() {
			Expect(ds.PlayQueue().Store(ctx, ownerQueue([]string{"t1", "t2"}, 1, 4200))).To(Succeed())

			room, err := svc.Create(ctx, "party", time.Hour)
			Expect(err).ToNot(HaveOccurred())
			Expect(room.ID).ToNot(BeEmpty())
			Expect(room.UserID).To(Equal(owner.ID))
			Expect(room.Description).To(Equal("party"))
			Expect(room.ExpiresAt).To(Equal(now.Add(time.Hour)))
			Expect(room.TrackIDs()).To(Equal([]string{"t1", "t2"}))
			Expect(room.Current).To(Equal(1))
			Expect(room.Position).To(Equal(int64(4200)))
			Expect(room.QueueVersion).To(BeZero())
			Expect(room.Items[0].Title).To(Equal("t1"))
		})

		It("defaults the TTL when none is given", func() {
			room, err := svc.Create(ctx, "", 0)
			Expect(err).ToNot(HaveOccurred())
			Expect(room.ExpiresAt).To(Equal(now.Add(roomTTL)))
		})

		It("rejects an unauthenticated caller", func() {
			_, err := svc.Create(GinkgoT().Context(), "", time.Hour)
			Expect(err).To(MatchError(model.ErrNotAuthorized))
		})
	})

	Describe("guest access and expiration", func() {
		var room *model.ListeningRoom

		BeforeEach(func() {
			Expect(ds.PlayQueue().Store(ctx, ownerQueue([]string{"t1", "t2", "t3"}, 0, 0))).To(Succeed())
			var err error
			room, err = svc.Create(ctx, "", time.Hour)
			Expect(err).ToNot(HaveOccurred())
		})

		It("lets a guest without credentials open the room while it is live", func() {
			opened, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(opened.ID).To(Equal(room.ID))
		})

		It("rejects an unknown room id without revealing owner data", func() {
			_, err := svc.Open(guestCtx, "does-not-exist")
			Expect(err).To(MatchError(model.ErrNotFound))
		})

		It("stops new guest access once the frozen clock passes the expiry", func() {
			now = now.Add(time.Hour + time.Second)
			_, err := svc.Open(guestCtx, room.ID)
			Expect(err).To(MatchError(model.ErrExpired))
		})

		It("stops new guest access immediately after revocation", func() {
			Expect(svc.Revoke(ctx, room.ID)).To(Succeed())
			_, err := svc.Open(guestCtx, room.ID)
			Expect(err).To(MatchError(model.ErrExpired))
		})

		It("does not let another user revoke the room", func() {
			otherCtx := request.WithUser(GinkgoT().Context(), other)
			err := svc.Revoke(otherCtx, room.ID)
			Expect(err).To(MatchError(model.ErrNotFound))

			_, err = svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Describe("Publish versioning", func() {
		var room *model.ListeningRoom

		BeforeEach(func() {
			Expect(ds.PlayQueue().Store(ctx, ownerQueue([]string{"t1", "t2"}, 0, 0))).To(Succeed())
			var err error
			room, err = svc.Create(ctx, "", 2*time.Hour)
			Expect(err).ToNot(HaveOccurred())
		})

		It("bumps only the state version when playback position changes (pause/resume)", func() {
			Expect(svc.Publish(ctx, ownerQueue([]string{"t1", "t2"}, 0, 5000))).To(Succeed())

			updated, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.QueueVersion).To(Equal(0))
			Expect(updated.StateVersion).To(Equal(1))
			Expect(updated.Position).To(Equal(int64(5000)))
		})

		It("bumps both versions when the current track changes", func() {
			Expect(svc.Publish(ctx, ownerQueue([]string{"t1", "t2"}, 1, 0))).To(Succeed())

			updated, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.QueueVersion).To(Equal(1))
			Expect(updated.StateVersion).To(Equal(1))
			Expect(updated.Current).To(Equal(1))
		})

		It("bumps both versions when the queue is reordered or replaced", func() {
			Expect(svc.Publish(ctx, ownerQueue([]string{"t2", "t1", "t3"}, 0, 0))).To(Succeed())

			updated, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.QueueVersion).To(Equal(1))
			Expect(updated.StateVersion).To(Equal(1))
			Expect(updated.TrackIDs()).To(Equal([]string{"t2", "t1", "t3"}))
		})

		It("keeps versions stable for an identical write", func() {
			Expect(svc.Publish(ctx, ownerQueue([]string{"t1", "t2"}, 0, 0))).To(Succeed())

			updated, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.QueueVersion).To(BeZero())
			Expect(updated.StateVersion).To(BeZero())
		})

		It("bumps the queue version when the owner clears the queue", func() {
			Expect(svc.Publish(ctx, ownerQueue(nil, 0, 0))).To(Succeed())

			updated, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.TrackIDs()).To(BeEmpty())
			Expect(updated.QueueVersion).To(Equal(1))
			Expect(updated.StateVersion).To(Equal(1))
		})

		It("skips expired and revoked rooms instead of reviving them", func() {
			Expect(svc.Revoke(ctx, room.ID)).To(Succeed())
			Expect(svc.Publish(ctx, ownerQueue([]string{"t9"}, 0, 99))).To(Succeed())

			stored, err := ds.ListeningRoom().Get(ctx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(stored.Revoked).To(BeTrue())
			Expect(stored.Position).To(BeZero())

			now = now.Add(3 * time.Hour)
			Expect(svc.Publish(ctx, ownerQueue([]string{"t1"}, 0, 0))).To(Succeed())
			_, err = svc.Open(guestCtx, room.ID)
			Expect(err).To(MatchError(model.ErrExpired))
		})
	})

	Describe("two guests reconnecting", func() {
		var room *model.ListeningRoom

		BeforeEach(func() {
			Expect(ds.PlayQueue().Store(ctx, ownerQueue([]string{"t1", "t2"}, 0, 0))).To(Succeed())
			var err error
			room, err = svc.Create(ctx, "", time.Hour)
			Expect(err).ToNot(HaveOccurred())
		})

		It("serves both guests the same versions, and keeps them consistent after a disconnect", func() {
			guestOne, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			listenerOne := svc.Subscribe(guestCtx, room.ID)
			DeferCleanup(listenerOne.Close)

			_, err = svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			listenerTwo := svc.Subscribe(guestCtx, room.ID)
			DeferCleanup(listenerTwo.Close)

			// Both guests receive the initial snapshot with identical versions.
			initialOne := <-listenerOne.Updates()
			initialTwo := <-listenerTwo.Updates()
			Expect(initialOne.QueueVersion).To(Equal(guestOne.QueueVersion))
			Expect(initialTwo).To(Equal(initialOne))

			// Guest one disconnects while the owner changes track and seeks.
			listenerOne.Close()
			Expect(svc.Publish(ctx, ownerQueue([]string{"t1", "t2"}, 1, 7000))).To(Succeed())

			// Guest two observes the new versions live.
			liveTwo := <-listenerTwo.Updates()
			Expect(liveTwo.Current).To(Equal(1))
			Expect(liveTwo.QueueVersion).To(Equal(1))
			Expect(liveTwo.StateVersion).To(Equal(1))

			// Guest one reconnects and gets the current state, matching guest two exactly.
			reconnected := svc.Subscribe(guestCtx, room.ID)
			DeferCleanup(reconnected.Close)
			rejoined := <-reconnected.Updates()
			Expect(rejoined).To(Equal(liveTwo))
			Expect(room.ListensInSync(rejoined.QueueVersion, rejoined.StateVersion)).To(BeFalse())

			current, err := svc.Open(guestCtx, room.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(current.ListensInSync(rejoined.QueueVersion, rejoined.StateVersion)).To(BeTrue())
		})

		It("closes a subscription when the room is revoked while a guest is connected", func() {
			listener := svc.Subscribe(guestCtx, room.ID)
			DeferCleanup(listener.Close)
			<-listener.Updates()

			Expect(svc.Revoke(ctx, room.ID)).To(Succeed())

			// Revocation closes the live channel and every subsequent Open is rejected.
			_, ok := <-listener.Updates()
			Expect(ok).To(BeFalse())
			_, err := svc.Open(guestCtx, room.ID)
			Expect(err).To(MatchError(model.ErrExpired))
		})

		It("stops a subscription when its request context is cancelled", func() {
			cancelled, cancel := context.WithCancel(guestCtx)
			stopped := svc.Subscribe(cancelled, room.ID)
			<-stopped.Updates()
			cancel()
			_, ok := <-stopped.Updates()
			Expect(ok).To(BeFalse())
		})

		It("does not change the owner's queue when a guest leaves", func() {
			listener := svc.Subscribe(guestCtx, room.ID)
			<-listener.Updates()
			listener.Close()

			pq, err := ds.PlayQueue().Retrieve(ctx, owner.ID)
			Expect(err).ToNot(HaveOccurred())
			Expect(pq.Items).To(HaveLen(2))
			Expect(pq.Current).To(BeZero())
		})
	})

	Describe("TrackToken", func() {
		It("mints a capability bound to the room that expires with it", func() {
			room, err := svc.Create(ctx, "", time.Hour)
			Expect(err).ToNot(HaveOccurred())

			token, err := svc.TrackToken(room, "t1")
			Expect(err).ToNot(HaveOccurred())
			Expect(token).ToNot(BeEmpty())

			claims, err := auth.ValidatePublic(token)
			Expect(err).ToNot(HaveOccurred())
			Expect(claims.ID).To(Equal("t1"))
			Expect(claims.RoomID).To(Equal(room.ID))
			Expect(claims.ExpiresAt.Equal(room.ExpiresAt)).To(BeTrue())
			Expect(claims.Subject).To(BeEmpty())
		})
	})
})
