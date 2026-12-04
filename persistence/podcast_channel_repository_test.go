package persistence

import (
	"context"
	"time"

	"github.com/deluan/rest"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/id"
	"github.com/navidrome/navidrome/model/request"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func randomSuffix() string { return id.NewRandom() }

var _ = Describe("PodcastChannelRepository", func() {
	var (
		ctx        context.Context
		adminCtx   context.Context
		regularCtx context.Context
		repo       model.PodcastChannelRepository
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		adminCtx = request.WithUser(ctx, adminUser)     // seeded admin "userid"
		regularCtx = request.WithUser(ctx, regularUser) // seeded regular "2222"
		repo = newSQLStore(testDB()).PodcastChannel()
	})

	newChannel := func(id, userID, feedURL string) *model.PodcastChannel {
		return &model.PodcastChannel{ID: id, UserID: userID, FeedURL: feedURL, Title: "Channel " + id, Status: model.PodcastStatusNew}
	}

	It("puts and gets a channel with timestamps and generated ids", func() {
		ch := &model.PodcastChannel{UserID: adminUser.ID, FeedURL: "https://feed.example.com/" + randomSuffix()}
		Expect(repo.Put(adminCtx, ch)).To(Succeed())
		DeferCleanup(func() { _ = repo.Delete(adminCtx, ch.ID) })

		Expect(ch.ID).ToNot(BeEmpty())
		Expect(ch.CreatedAt).ToNot(BeZero())
		Expect(ch.UpdatedAt).ToNot(BeZero())

		got, err := repo.Get(adminCtx, ch.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.FeedURL).To(Equal(ch.FeedURL))
		Expect(got.UserID).To(Equal(adminUser.ID))
	})

	It("scopes reads to the logged-in user and lets admins see all", func() {
		ch := newChannel("pod-ch-owner-"+randomSuffix(), adminUser.ID, "https://owned.example.com/"+randomSuffix())
		Expect(repo.Put(adminCtx, ch)).To(Succeed())
		DeferCleanup(func() { _ = repo.Delete(adminCtx, ch.ID) })

		_, err := repo.Get(regularCtx, ch.ID)
		Expect(err).To(MatchError(model.ErrNotFound))

		allRegular, err := repo.GetAll(regularCtx)
		Expect(err).ToNot(HaveOccurred())
		for i := range allRegular {
			Expect(allRegular[i].UserID).To(Equal(regularUser.ID))
		}

		gotAdmin, err := repo.Get(adminCtx, ch.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(gotAdmin.ID).To(Equal(ch.ID))
	})

	It("finds a channel by feed URL within the user scope", func() {
		feedURL := "https://lookup.example.com/" + randomSuffix()
		ch := newChannel("pod-ch-lookup-"+randomSuffix(), regularUser.ID, feedURL)
		Expect(repo.Put(regularCtx, ch)).To(Succeed())
		DeferCleanup(func() { _ = repo.Delete(request.WithUser(ctx, adminUser), ch.ID) })

		got, err := repo.GetByFeedURL(regularCtx, feedURL)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.ID).To(Equal(ch.ID))

		_, err = repo.GetByFeedURL(adminCtx, "https://does-not-exist.example.com/"+randomSuffix())
		Expect(err).To(MatchError(model.ErrNotFound))
	})

	It("rejects a duplicate subscription of the same feed by the same user", func() {
		feedURL := "https://dup.example.com/" + randomSuffix()
		ch1 := newChannel("pod-ch-dup1-"+randomSuffix(), regularUser.ID, feedURL)
		ch2 := newChannel("pod-ch-dup2-"+randomSuffix(), regularUser.ID, feedURL)
		Expect(repo.Put(regularCtx, ch1)).To(Succeed())
		DeferCleanup(func() { _ = repo.Delete(request.WithUser(ctx, adminUser), ch1.ID) })
		Expect(repo.Put(regularCtx, ch2)).To(HaveOccurred())
	})

	It("updates sync metadata", func() {
		ch := newChannel("pod-ch-sync-"+randomSuffix(), adminUser.ID, "https://sync.example.com/"+randomSuffix())
		Expect(repo.Put(adminCtx, ch)).To(Succeed())
		DeferCleanup(func() { _ = repo.Delete(adminCtx, ch.ID) })

		refreshed := time.Now().UTC().Truncate(time.Second)
		Expect(repo.UpdateSync(adminCtx, ch.ID, model.PodcastSyncFields{
			Title: "Refreshed Title", Description: "new desc", Link: "https://link.example.com",
			ImageURL: "https://img.example.com/a.jpg", Status: model.PodcastStatusCompleted,
			ErrorMessage: "", LastRefreshedAt: &refreshed,
		})).To(Succeed())

		got, err := repo.Get(adminCtx, ch.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.Title).To(Equal("Refreshed Title"))
		Expect(got.Description).To(Equal("new desc"))
		Expect(got.Link).To(Equal("https://link.example.com"))
		Expect(got.ImageURL).To(Equal("https://img.example.com/a.jpg"))
		Expect(got.Status).To(Equal(model.PodcastStatusCompleted))
		Expect(got.LastRefreshedAt).ToNot(BeNil())
	})

	It("enforces ownership on delete", func() {
		ch := newChannel("pod-ch-del-"+randomSuffix(), adminUser.ID, "https://delete.example.com/"+randomSuffix())
		Expect(repo.Put(adminCtx, ch)).To(Succeed())

		err := repo.Delete(regularCtx, ch.ID)
		Expect(err).To(MatchError(rest.ErrPermissionDenied))

		// The row still exists after the denied delete.
		_, err = repo.Get(adminCtx, ch.ID)
		Expect(err).ToNot(HaveOccurred())

		Expect(repo.Delete(adminCtx, ch.ID)).To(Succeed())
		_, err = repo.Get(adminCtx, ch.ID)
		Expect(err).To(MatchError(model.ErrNotFound))

		Expect(repo.Delete(adminCtx, "missing-"+randomSuffix())).To(MatchError(model.ErrNotFound))
	})
})
