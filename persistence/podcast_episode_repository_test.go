package persistence

import (
	"context"
	"time"

	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("PodcastEpisodeRepository", func() {
	var (
		ctx        context.Context
		adminCtx   context.Context
		regularCtx context.Context
		channels   model.PodcastChannelRepository
		episodes   model.PodcastEpisodeRepository
		channelID  string
		ownerCtx   context.Context
	)

	BeforeEach(func() {
		ctx = GinkgoT().Context()
		adminCtx = request.WithUser(ctx, adminUser)
		regularCtx = request.WithUser(ctx, regularUser)
		channels = newSQLStore(testDB()).PodcastChannel()
		episodes = newSQLStore(testDB()).PodcastEpisode()

		channel := &model.PodcastChannel{
			ID: "pod-ep-ch-" + randomSuffix(), UserID: adminUser.ID,
			FeedURL: "https://episodes.example.com/" + randomSuffix(), Title: "Episode Repo Channel",
			Status: model.PodcastStatusCompleted,
		}
		Expect(channels.Put(adminCtx, channel)).To(Succeed())
		channelID = channel.ID
		ownerCtx = adminCtx
		DeferCleanup(func() { _ = channels.Delete(adminCtx, channelID) })
	})

	ep := func(guid, title string, pub *time.Time) model.PodcastEpisode {
		return model.PodcastEpisode{
			UserID: adminUser.ID, GUID: guid, Title: title,
			Description: "desc " + guid, URL: "https://media.example.com/" + guid + ".mp3",
			MimeType: "audio/mpeg", PubDate: pub, Duration: 120, BytesTotal: 1000,
			Status: model.PodcastStatusNew,
		}
	}

	It("inserts episodes with generated ids and deduplicates by (channel, guid)", func() {
		pub1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		pub2 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		removed, err := episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{
			ep("guid-1", "First", &pub1), ep("guid-2", "Second", &pub2),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(removed).To(BeEmpty())

		all, err := episodes.GetAllByChannel(ownerCtx, channelID)
		Expect(err).ToNot(HaveOccurred())
		Expect(all).To(HaveLen(2))
		for i := range all {
			Expect(all[i].ID).ToNot(BeEmpty())
			Expect(all[i].ChannelID).To(Equal(channelID))
			Expect(all[i].CreatedAt).ToNot(BeZero())
		}

		// Reconcile the same GUIDs again: no duplicate rows, ids stable.
		idsBefore := episodeRepoIDs(all)
		_, err = episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{
			ep("guid-1", "First Updated", &pub1), ep("guid-2", "Second", &pub2),
		})
		Expect(err).ToNot(HaveOccurred())
		all, err = episodes.GetAllByChannel(ownerCtx, channelID)
		Expect(err).ToNot(HaveOccurred())
		Expect(all).To(HaveLen(2))
		Expect(episodeRepoIDs(all)).To(ConsistOf(idsBefore[0], idsBefore[1]))
		updated := findRepoEpisode(all, "guid-1")
		Expect(updated.Title).To(Equal("First Updated"))
	})

	It("updates matched GUID metadata but preserves download state", func() {
		_, err := episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{ep("keep", "Original", nil)})
		Expect(err).ToNot(HaveOccurred())
		all, _ := episodes.GetAllByChannel(ownerCtx, channelID)
		target := findRepoEpisode(all, "keep")

		Expect(episodes.UpdateDownload(ctx, target.ID, model.PodcastStatusCompleted,
			"user/channel/keep.mp3", 4242, "")).To(Succeed())

		_, err = episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{ep("keep", "Refreshed", nil)})
		Expect(err).ToNot(HaveOccurred())
		all, _ = episodes.GetAllByChannel(ownerCtx, channelID)
		updated := findRepoEpisode(all, "keep")
		Expect(updated.Title).To(Equal("Refreshed"))
		Expect(updated.Status).To(Equal(model.PodcastStatusCompleted))
		Expect(updated.LocalPath).To(Equal("user/channel/keep.mp3"))
		Expect(updated.BytesDownloaded).To(Equal(int64(4242)))
	})

	It("deletes GUIDs absent from the new feed and returns the removed rows", func() {
		_, err := episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{
			ep("a", "A", nil), ep("b", "B", nil), ep("c", "C", nil),
		})
		Expect(err).ToNot(HaveOccurred())

		removed, err := episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{
			ep("a", "A", nil), ep("c", "C", nil), ep("d", "D", nil),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(removed).To(HaveLen(1))
		Expect(removed[0].GUID).To(Equal("b"))

		all, err := episodes.GetAllByChannel(ownerCtx, channelID)
		Expect(err).ToNot(HaveOccurred())
		Expect(episodeRepoGUIDs(all)).To(ConsistOf("a", "c", "d"))
	})

	It("scopes reads and deletes to the owning user", func() {
		_, err := episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{ep("owned", "Owned", nil)})
		Expect(err).ToNot(HaveOccurred())
		all, _ := episodes.GetAllByChannel(ownerCtx, channelID)
		target := all[0]

		_, err = episodes.Get(regularCtx, target.ID)
		Expect(err).To(MatchError(model.ErrNotFound))

		got, err := episodes.Get(adminCtx, target.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.GUID).To(Equal("owned"))

		_, err = episodes.Delete(regularCtx, target.ID)
		Expect(err).To(MatchError(model.ErrNotFound))
		_, err = episodes.Get(adminCtx, target.ID)
		Expect(err).ToNot(HaveOccurred(), "denied delete must leave the row")

		deleted, err := episodes.Delete(adminCtx, target.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(deleted.ID).To(Equal(target.ID))
		_, err = episodes.Get(adminCtx, target.ID)
		Expect(err).To(MatchError(model.ErrNotFound))

		_, err = episodes.Delete(adminCtx, "missing-"+randomSuffix())
		Expect(err).To(MatchError(model.ErrNotFound))
	})

	It("returns newest episodes ordered by publication date and bounded by limit", func() {
		pubs := []*time.Time{
			timePtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			timePtr(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)),
			timePtr(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)),
		}
		input := make(model.PodcastEpisodes, 0, 3)
		for i, p := range pubs {
			input = append(input, ep("new-"+string(rune('a'+i)), "New "+string(rune('a'+i)), p))
		}
		_, err := episodes.Reconcile(ctx, channelID, input)
		Expect(err).ToNot(HaveOccurred())

		newest, err := episodes.GetNewest(adminCtx, 2)
		Expect(err).ToNot(HaveOccurred())
		Expect(newest).To(HaveLen(2))
		Expect(newest[0].GUID).To(Equal("new-c"))
		Expect(newest[1].GUID).To(Equal("new-b"))

		// A regular user sees none of the admin-owned channel's episodes.
		regularNewest, err := episodes.GetNewest(regularCtx, 20)
		Expect(err).ToNot(HaveOccurred())
		for i := range regularNewest {
			Expect(regularNewest[i].UserID).To(Equal(regularUser.ID))
		}
	})

	It("DeleteByChannel removes all episodes and returns them", func() {
		_, err := episodes.Reconcile(ctx, channelID, model.PodcastEpisodes{
			ep("x", "X", nil), ep("y", "Y", nil),
		})
		Expect(err).ToNot(HaveOccurred())

		deleted, err := episodes.DeleteByChannel(ctx, channelID)
		Expect(err).ToNot(HaveOccurred())
		Expect(deleted).To(HaveLen(2))

		all, err := episodes.GetAllByChannel(ownerCtx, channelID)
		Expect(err).ToNot(HaveOccurred())
		Expect(all).To(BeEmpty())
	})
})

func timePtr(t time.Time) *time.Time { return &t }

func episodeRepoIDs(eps model.PodcastEpisodes) []string {
	out := make([]string, 0, len(eps))
	for i := range eps {
		out = append(out, eps[i].ID)
	}
	return out
}

func episodeRepoGUIDs(eps model.PodcastEpisodes) []string {
	out := make([]string, 0, len(eps))
	for i := range eps {
		out = append(out, eps[i].GUID)
	}
	return out
}

func findRepoEpisode(eps model.PodcastEpisodes, guid string) *model.PodcastEpisode {
	for i := range eps {
		if eps[i].GUID == guid {
			return &eps[i]
		}
	}
	return nil
}
