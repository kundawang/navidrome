package persistence

import (
	"context"
	"time"

	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ListeningRoomRepository", func() {
	var (
		repo model.ListeningRoomRepository
		ctx  context.Context
	)

	BeforeEach(func() {
		ctx = log.NewContext(GinkgoT().Context())
		repo = newSQLStore(testDB()).ListeningRoom()
		Expect(repo).ToNot(BeNil())
	})

	putRoomTracks := func(ids ...string) model.MediaFiles {
		GinkgoHelper()
		tracks := make(model.MediaFiles, 0, len(ids))
		for _, id := range ids {
			tracks = append(tracks, model.MediaFile{ID: id})
		}
		return tracks
	}

	aRoom := func(id string, tracks model.MediaFiles) *model.ListeningRoom {
		now := time.Now().UTC().Truncate(time.Second)
		return &model.ListeningRoom{
			ID:           id,
			UserID:       "userid",
			Description:  "party",
			ExpiresAt:    now.Add(time.Hour),
			QueueVersion: 2,
			StateVersion: 3,
			Current:      1,
			Position:     9876,
			Items:        tracks,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
	}

	Describe("Save and Get", func() {
		It("round-trips a room and hydrates its tracks in queue order", func() {
			room := aRoom("room-1", putRoomTracks(songComeTogether.ID, songDayInALife.ID))
			Expect(repo.Save(ctx, room)).To(Succeed())

			loaded, err := repo.Get(ctx, "room-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(loaded.ID).To(Equal("room-1"))
			Expect(loaded.UserID).To(Equal("userid"))
			Expect(loaded.Description).To(Equal("party"))
			Expect(loaded.Revoked).To(BeFalse())
			Expect(loaded.QueueVersion).To(Equal(2))
			Expect(loaded.StateVersion).To(Equal(3))
			Expect(loaded.Current).To(Equal(1))
			Expect(loaded.Position).To(Equal(int64(9876)))
			Expect(loaded.TrackIDs()).To(Equal([]string{songComeTogether.ID, songDayInALife.ID}))
			Expect(loaded.Items[0].Title).ToNot(BeEmpty())
		})

		It("updates an existing room in place", func() {
			room := aRoom("room-2", putRoomTracks(songComeTogether.ID))
			Expect(repo.Save(ctx, room)).To(Succeed())

			room.Revoked = true
			room.QueueVersion = 5
			room.Items = putRoomTracks(songDayInALife.ID, songComeTogether.ID)
			Expect(repo.Save(ctx, room)).To(Succeed())

			loaded, err := repo.Get(ctx, "room-2")
			Expect(err).ToNot(HaveOccurred())
			Expect(loaded.Revoked).To(BeTrue())
			Expect(loaded.QueueVersion).To(Equal(5))
			Expect(loaded.TrackIDs()).To(Equal([]string{songDayInALife.ID, songComeTogether.ID}))
		})

		It("returns ErrNotFound for an unknown room", func() {
			_, err := repo.Get(ctx, "missing")
			Expect(err).To(MatchError(model.ErrNotFound))
		})

		It("drops tracks that no longer exist while keeping the remaining order", func() {
			room := aRoom("room-3", putRoomTracks(songComeTogether.ID, "ghost-track", songDayInALife.ID))
			Expect(repo.Save(ctx, room)).To(Succeed())

			loaded, err := repo.Get(ctx, "room-3")
			Expect(err).ToNot(HaveOccurred())
			Expect(loaded.TrackIDs()).To(Equal([]string{songComeTogether.ID, songDayInALife.ID}))
		})
	})

	Describe("GetAllByUser", func() {
		It("returns only the given user's rooms, newest first", func() {
			ownerID := "lr-suite-owner"
			Expect(newSQLStore(testDB()).User().Put(ctx, &model.User{ID: ownerID, UserName: ownerID})).To(Succeed())
			first := aRoom("room-a", putRoomTracks(songComeTogether.ID))
			later := aRoom("room-b", putRoomTracks(songDayInALife.ID))
			first.UserID, later.UserID = ownerID, ownerID
			later.CreatedAt = first.CreatedAt.Add(time.Minute)
			later.UpdatedAt = later.CreatedAt
			other := aRoom("room-c", putRoomTracks(songComeTogether.ID))
			other.UserID = "3333"
			Expect(repo.Save(ctx, first)).To(Succeed())
			Expect(repo.Save(ctx, later)).To(Succeed())
			Expect(repo.Save(ctx, other)).To(Succeed())

			rooms, err := repo.GetAllByUser(ctx, ownerID)
			Expect(err).ToNot(HaveOccurred())
			Expect(rooms).To(HaveLen(2))
			Expect(rooms[0].ID).To(Equal("room-b"))
			Expect(rooms[1].ID).To(Equal("room-a"))
			Expect(rooms[0].TrackIDs()).To(Equal([]string{songDayInALife.ID}))
		})
	})

	Describe("Delete", func() {
		It("removes the room", func() {
			Expect(repo.Save(ctx, aRoom("room-d", putRoomTracks(songComeTogether.ID)))).To(Succeed())
			Expect(repo.Delete(ctx, "room-d")).To(Succeed())
			_, err := repo.Get(ctx, "room-d")
			Expect(err).To(MatchError(model.ErrNotFound))
		})
	})
})
