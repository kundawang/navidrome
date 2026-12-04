package podcast

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/persistence"
	"github.com/navidrome/navidrome/utils/netguard"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	testUserA = "pod-user-alice"
	testUserB = "pod-user-bob"
)

func loopbackClient(timeout time.Duration) *http.Client {
	return newTestGuardedClient(timeout,
		netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
}

func findEpisode(eps model.PodcastEpisodes, guid string) *model.PodcastEpisode {
	for i := range eps {
		if eps[i].GUID == guid {
			return &eps[i]
		}
	}
	return nil
}

func episodeIDs(eps model.PodcastEpisodes) []string {
	ids := make([]string, 0, len(eps))
	for i := range eps {
		ids = append(ids, eps[i].ID)
	}
	return ids
}

func feedWithTwoEpisodes(media *fakeMedia) []byte {
	return buildRSS("Fake Show", []feedEpisodeSpec{
		{GUID: "g1", Title: "Episode One", Description: "desc one", PubDate: "Fri, 01 Dec 2026 10:00:00 +0000",
			Duration: "300", MediaURL: media.URL("/ep1.mp3"), MIME: "audio/mpeg", Length: "11"},
		{GUID: "g2", Title: "Episode Two", Description: "desc two", PubDate: "Sat, 02 Dec 2026 11:00:00 +0000",
			Duration: "1:00", MediaURL: media.URL("/ep2.mp3"), MIME: "audio/mpeg", Length: "22"},
	})
}

var _ = Describe("Podcast Service", func() {
	var (
		ds      model.DataStore
		storage string
		svc     *Service
		ctxA    context.Context
		ctxB    context.Context
		sysCtx  context.Context
	)

	BeforeEach(func() {
		ctx := GinkgoT().Context()
		ds = persistence.New(db.Db())
		storage = GinkgoT().TempDir()
		svc = NewService(ds, WithHTTPClient(loopbackClient(30*time.Second)), WithStorageRoot(storage))

		Expect(ds.User().Put(ctx, &model.User{ID: testUserA, UserName: "alice", Name: "Alice"})).To(Succeed())
		Expect(ds.User().Put(ctx, &model.User{ID: testUserB, UserName: "bob", Name: "Bob"})).To(Succeed())
		ctxA = request.WithUser(ctx, model.User{ID: testUserA, UserName: "alice"})
		ctxB = request.WithUser(ctx, model.User{ID: testUserB, UserName: "bob"})
		sysCtx = ctx
	})

	It("subscribes to a fake feed and stores channel and GUID-deduplicated episodes", func() {
		media := newFakeMedia([]byte("audio-bytes-1"), "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(feedWithTwoEpisodes(media))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		Expect(channel.ID).ToNot(BeEmpty())
		Expect(channel.UserID).To(Equal(testUserA))

		channels, err := svc.Channels(ctxA, "")
		Expect(err).ToNot(HaveOccurred())
		Expect(channels).To(HaveLen(1))
		Expect(channels[0].Title).To(Equal("Fake Show"))
		Expect(channels[0].Status).To(Equal(model.PodcastStatusCompleted))
		Expect(channels[0].FeedURL).To(Equal(feed.URL()))

		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(2))
		// Newest publication first: g2 (Dec 2) precedes g1 (Dec 1).
		Expect(eps[0].GUID).To(Equal("g2"))
		Expect(eps[1].GUID).To(Equal("g1"))

		ep1 := findEpisode(eps, "g1")
		Expect(ep1).ToNot(BeNil())
		Expect(ep1.Title).To(Equal("Episode One"))
		Expect(ep1.Duration).To(Equal(int64(300)))
		Expect(ep1.BytesTotal).To(Equal(int64(11)))
		Expect(ep1.MimeType).To(Equal("audio/mpeg"))
		Expect(ep1.PubDate).ToNot(BeNil())
		Expect(ep1.Status).To(Equal(model.PodcastStatusNew))
	})

	It("treats repeated subscriptions to the same feed as the same channel", func() {
		media := newFakeMedia([]byte("x"), "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(feedWithTwoEpisodes(media))
		DeferCleanup(feed.Close)

		first, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		second, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		Expect(second.ID).To(Equal(first.ID))

		channels, err := svc.Channels(ctxA, "")
		Expect(err).ToNot(HaveOccurred())
		Expect(channels).To(HaveLen(1))
	})

	It("rejects non-http(s) subscription URLs without creating a channel", func() {
		_, err := svc.CreateChannel(ctxA, "file:///etc/passwd")
		Expect(err).To(MatchError(ErrUnsafeURL))
		Expect(errors.Is(err, ErrUnsafeURL)).To(BeTrue())

		channels, err := svc.Channels(ctxA, "")
		Expect(err).ToNot(HaveOccurred())
		Expect(channels).To(BeEmpty())
	})

	It("updates metadata and adds episodes by GUID while preserving IDs and download state", func() {
		media := newFakeMedia([]byte("x"), "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(feedWithTwoEpisodes(media))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		epsBefore, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		g1ID := findEpisode(epsBefore, "g1").ID
		g2ID := findEpisode(epsBefore, "g2").ID

		// Simulate g1 having been downloaded; reconciliation must keep that state.
		Expect(ds.PodcastEpisode().UpdateDownload(ctxA, g1ID, model.PodcastStatusCompleted,
			testUserA+"/"+channel.ID+"/"+g1ID+".mp3", 123, "")).To(Succeed())

		v2 := buildRSS("Fake Show Updated", []feedEpisodeSpec{
			{GUID: "g1", Title: "Episode One Renamed", Description: "updated desc",
				PubDate: "Fri, 01 Dec 2026 10:00:00 +0000", Duration: "301",
				MediaURL: media.URL("/ep1-v2.mp3"), MIME: "audio/mpeg", Length: "11"},
			{GUID: "g2", Title: "Episode Two", Description: "desc two",
				PubDate: "Sat, 02 Dec 2026 11:00:00 +0000", Duration: "1:00",
				MediaURL: media.URL("/ep2.mp3"), MIME: "audio/mpeg", Length: "22"},
			{GUID: "g3", Title: "Episode Three", Description: "new",
				PubDate: "Sun, 03 Dec 2026 09:00:00 +0000", Duration: "45",
				MediaURL: media.URL("/ep3.mp3"), MIME: "audio/mpeg", Length: "3"},
		})
		feed.setBody(v2)
		Expect(svc.SyncChannel(ctxA, channel.ID)).To(Succeed())

		epsAfter, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(epsAfter).To(HaveLen(3))

		g1 := findEpisode(epsAfter, "g1")
		Expect(g1.ID).To(Equal(g1ID), "stable GUID keeps the episode id")
		Expect(g1.Title).To(Equal("Episode One Renamed"))
		Expect(g1.Description).To(Equal("updated desc"))
		Expect(g1.Duration).To(Equal(int64(301)))
		Expect(g1.URL).To(Equal(media.URL("/ep1-v2.mp3")))
		Expect(g1.Status).To(Equal(model.PodcastStatusCompleted))
		Expect(g1.LocalPath).To(Equal(testUserA + "/" + channel.ID + "/" + g1ID + ".mp3"))
		Expect(g1.BytesDownloaded).To(Equal(int64(123)))

		Expect(findEpisode(epsAfter, "g2").ID).To(Equal(g2ID))
		g3 := findEpisode(epsAfter, "g3")
		Expect(g3).ToNot(BeNil())
		Expect(g3.Title).To(Equal("Episode Three"))

		// A repeated refresh with the same body is idempotent.
		Expect(svc.SyncChannel(ctxA, channel.ID)).To(Succeed())
		epsRepeat, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(epsRepeat).To(HaveLen(3))
		Expect(episodeIDs(epsRepeat)).To(ConsistOf(g1ID, g2ID, g3.ID))
	})

	It("removes episodes dropped by a successfully refreshed feed", func() {
		media := newFakeMedia([]byte("x"), "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(buildRSS("Shrinking Show", []feedEpisodeSpec{
			{GUID: "g1", Title: "One", PubDate: "Fri, 01 Dec 2026 10:00:00 +0000", MediaURL: media.URL("/1.mp3")},
			{GUID: "g2", Title: "Two", PubDate: "Sat, 02 Dec 2026 10:00:00 +0000", MediaURL: media.URL("/2.mp3")},
			{GUID: "g3", Title: "Three", PubDate: "Sun, 03 Dec 2026 10:00:00 +0000", MediaURL: media.URL("/3.mp3")},
		}))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(3))

		feed.setBody(buildRSS("Shrinking Show", []feedEpisodeSpec{
			{GUID: "g1", Title: "One", PubDate: "Fri, 01 Dec 2026 10:00:00 +0000", MediaURL: media.URL("/1.mp3")},
		}))
		Expect(svc.SyncChannel(ctxA, channel.ID)).To(Succeed())

		eps, err = svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(1))
		Expect(eps[0].GUID).To(Equal("g1"))

		all, err := ds.PodcastEpisode().GetAllByChannel(sysCtx, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(all).To(HaveLen(1))
	})

	It("keeps the old episode set when the feed document is invalid", func() {
		media := newFakeMedia([]byte("x"), "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(feedWithTwoEpisodes(media))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())

		feed.setInvalid()
		err = svc.SyncChannel(ctxA, channel.ID)
		Expect(err).To(HaveOccurred())

		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(2))
		Expect(episodeGUIDs(eps)).To(ConsistOf("g1", "g2"))
		Expect(findEpisode(eps, "g1").Title).To(Equal("Episode One"))

		channels, err := svc.Channels(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(channels[0].Status).To(Equal(model.PodcastStatusError))
		Expect(channels[0].ErrorMessage).ToNot(BeEmpty())

		// A later valid refresh recovers the channel.
		feed.setBody(feedWithTwoEpisodes(media))
		Expect(svc.SyncChannel(ctxA, channel.ID)).To(Succeed())
		channels, err = svc.Channels(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(channels[0].Status).To(Equal(model.PodcastStatusCompleted))
		eps, err = svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(2))
	})

	It("keeps the old episode set when the feed fetch times out", func() {
		slowClient := loopbackClient(250 * time.Millisecond)
		slowSvc := NewService(ds, WithHTTPClient(slowClient), WithStorageRoot(storage))

		media := newFakeMedia([]byte("x"), "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(feedWithTwoEpisodes(media))
		DeferCleanup(feed.Close)

		feed.setSlow(2 * time.Second)
		channel, err := slowSvc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred(), "subscription is persisted even if the first refresh fails")
		eps, err := slowSvc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(BeEmpty())

		feed.setBody(feedWithTwoEpisodes(media))
		Expect(slowSvc.SyncChannel(ctxA, channel.ID)).To(Succeed())
		eps, err = slowSvc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(2))

		feed.setSlow(2 * time.Second)
		err = slowSvc.SyncChannel(ctxA, channel.ID)
		Expect(err).To(HaveOccurred())
		eps, err = slowSvc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(2), "timed-out refresh must not wipe episodes")
	})

	It("blocks malicious redirects to internal addresses and preserves old episodes", func() {
		media := newFakeMedia([]byte("x"), "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(feedWithTwoEpisodes(media))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(2))

		// The redirector (the feed server) is allowed on 127.0.0.1/32; redirect targets are not.
		secClient := newTestGuardedClient(5*time.Second, netip.MustParsePrefix("127.0.0.1/32"))
		secSvc := NewService(ds, WithFeedClient(secClient), WithDownloadClient(secClient), WithStorageRoot(storage))

		feed.setRedirect("http://169.254.169.254/latest/meta-data/")
		err = secSvc.SyncChannel(ctxA, channel.ID)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, netguard.ErrPrivateAddress)).To(BeTrue())
		Expect(episodeCount(ctxA, svc, channel.ID)).To(Equal(2))

		feed.setRedirect("file:///etc/passwd")
		err = secSvc.SyncChannel(ctxA, channel.ID)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("scheme"))
		Expect(episodeCount(ctxA, svc, channel.ID)).To(Equal(2))

		secret := newFakeMedia([]byte("SECRET-INTERNAL"), "text/plain")
		DeferCleanup(secret.Close)
		internalTarget := "http://127.0.0.2" + mustPort(secret.server.URL) + "/secret"
		feed.setRedirect(internalTarget)
		err = secSvc.SyncChannel(ctxA, channel.ID)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, netguard.ErrPrivateAddress)).To(BeTrue())
		Expect(secret.Hits()).To(BeZero(), "the internal target must never be contacted")
		Expect(episodeCount(ctxA, svc, channel.ID)).To(Equal(2))
	})

	It("runs concurrent refreshes without duplicating GUID rows", func() {
		media := newFakeMedia([]byte("x"), "audio/mpeg")
		DeferCleanup(media.Close)
		specs := make([]feedEpisodeSpec, 0, 5)
		for i := 1; i <= 5; i++ {
			specs = append(specs, feedEpisodeSpec{
				GUID: "c" + string(rune('0'+i)), Title: "Concurrent " + string(rune('0'+i)),
				PubDate:  "Mon, 01 Dec 2026 10:0" + string(rune('0'+i)) + ":00 +0000",
				MediaURL: media.URL("/c" + string(rune('0'+i)) + ".mp3"),
			})
		}
		feed := newFakeFeed(buildRSS("Concurrent Show", specs))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())

		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errCh <- svc.SyncChannel(ctxA, channel.ID)
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			Expect(err).ToNot(HaveOccurred())
		}

		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps).To(HaveLen(5))
		ids := map[string]struct{}{}
		for i := range eps {
			ids[eps[i].ID] = struct{}{}
		}
		Expect(ids).To(HaveLen(5))
	})

	It("downloads an episode into the subscriber's directory with the exact bytes", func() {
		payload := []byte("ID3\x03\x00fake-mp3-episode-payload")
		media := newFakeMedia(payload, "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(buildRSS("Download Show", []feedEpisodeSpec{
			{GUID: "dl1", Title: "Downloadable", MediaURL: media.URL("/episode.mp3"),
				MIME: "audio/mpeg", Length: "30"},
		}))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		ep := eps[0]

		got, err := svc.DownloadEpisode(ctxA, ep.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(got.Status).To(Equal(model.PodcastStatusCompleted))
		expectedRel := filepath.ToSlash(filepath.Join(testUserA, channel.ID, ep.ID+".mp3"))
		Expect(got.LocalPath).To(Equal(expectedRel))

		abs := filepath.Join(storage, filepath.FromSlash(expectedRel))
		data, err := os.ReadFile(abs)
		Expect(err).ToNot(HaveOccurred())
		Expect(data).To(Equal(payload))
		info, err := os.Stat(abs)
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		Expect(media.Hits()).To(Equal(int32(1)))

		// A second download reuses the intact file instead of fetching again.
		_, err = svc.DownloadEpisode(ctxA, ep.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(media.Hits()).To(Equal(int32(1)))

		stored, err := ds.PodcastEpisode().Get(ctxA, ep.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(stored.Status).To(Equal(model.PodcastStatusCompleted))
		Expect(stored.BytesDownloaded).To(Equal(int64(len(payload))))
		Expect(stored.DownloadedAt).ToNot(BeNil())
	})

	It("resolves relative enclosure URLs against the feed URL before downloading", func() {
		payload := []byte("relative-enclosure-bytes")
		doc := buildRSS("Relative Show", []feedEpisodeSpec{
			{GUID: "rel-1", Title: "Relative", MediaURL: "audio/ep.mp3", MIME: "audio/mpeg"},
		})
		mux := http.NewServeMux()
		mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write(doc)
		})
		mux.HandleFunc("/audio/ep.mp3", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(payload)
		})
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)

		channel, err := svc.CreateChannel(ctxA, srv.URL+"/feed.xml")
		Expect(err).ToNot(HaveOccurred())
		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(eps[0].URL).To(Equal(srv.URL + "/audio/ep.mp3"))

		got, err := svc.DownloadEpisode(ctxA, eps[0].ID)
		Expect(err).ToNot(HaveOccurred())
		data, err := os.ReadFile(filepath.Join(storage, filepath.FromSlash(got.LocalPath)))
		Expect(err).ToNot(HaveOccurred())
		Expect(data).To(Equal(payload))
	})

	It("isolates channels, episodes and downloaded files between users", func() {
		payloadA := []byte("alice-only-audio-bytes")
		mediaA := newFakeMedia(payloadA, "audio/mpeg")
		DeferCleanup(mediaA.Close)
		feedA := newFakeFeed(buildRSS("Alice Show", []feedEpisodeSpec{
			{GUID: "a1", Title: "Alice Episode", MediaURL: mediaA.URL("/a.mp3"), MIME: "audio/mpeg"},
		}))
		DeferCleanup(feedA.Close)

		chA, err := svc.CreateChannel(ctxA, feedA.URL())
		Expect(err).ToNot(HaveOccurred())
		epsA, err := svc.Episodes(ctxA, chA.ID)
		Expect(err).ToNot(HaveOccurred())
		epA := epsA[0]
		_, err = svc.DownloadEpisode(ctxA, epA.ID)
		Expect(err).ToNot(HaveOccurred())

		// Bob has no visibility into Alice's subscription.
		_, err = svc.Channels(ctxB, chA.ID)
		Expect(err).To(MatchError(model.ErrNotFound))
		chansB, err := svc.Channels(ctxB, "")
		Expect(err).ToNot(HaveOccurred())
		Expect(chansB).To(BeEmpty())
		epsB, err := svc.Episodes(ctxB, chA.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(epsB).To(BeEmpty())

		// Bob cannot download, delete or refresh Alice's resources.
		_, err = svc.DownloadEpisode(ctxB, epA.ID)
		Expect(err).To(MatchError(model.ErrNotFound))
		Expect(mediaA.Hits()).To(Equal(int32(1)))
		Expect(svc.DeleteChannel(ctxB, chA.ID)).To(MatchError(model.ErrNotFound))
		Expect(svc.DeleteEpisode(ctxB, epA.ID)).To(MatchError(model.ErrNotFound))

		// Alice's file remains in her own area; Bob has no storage directory yet.
		aliceFile := filepath.Join(storage, testUserA, chA.ID, epA.ID+".mp3")
		Expect(aliceFile).To(BeARegularFile())
		_, statErr := os.Stat(filepath.Join(storage, testUserB))
		Expect(os.IsNotExist(statErr)).To(BeTrue())

		// Bob subscribes and downloads his own episode into his own area.
		payloadB := []byte("bob-only-audio-bytes")
		mediaB := newFakeMedia(payloadB, "audio/mpeg")
		DeferCleanup(mediaB.Close)
		feedB := newFakeFeed(buildRSS("Bob Show", []feedEpisodeSpec{
			{GUID: "b1", Title: "Bob Episode", MediaURL: mediaB.URL("/b.mp3"), MIME: "audio/mpeg"},
		}))
		DeferCleanup(feedB.Close)

		chB, err := svc.CreateChannel(ctxB, feedB.URL())
		Expect(err).ToNot(HaveOccurred())
		epsB2, err := svc.Episodes(ctxB, chB.ID)
		Expect(err).ToNot(HaveOccurred())
		epB := epsB2[0]
		gotB, err := svc.DownloadEpisode(ctxB, epB.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(gotB.LocalPath).To(HavePrefix(filepath.ToSlash(filepath.Join(testUserB, chB.ID))))
		bobFile := filepath.Join(storage, filepath.FromSlash(gotB.LocalPath))
		Expect(bobFile).To(BeARegularFile())
		dataB, err := os.ReadFile(bobFile)
		Expect(err).ToNot(HaveOccurred())
		Expect(dataB).To(Equal(payloadB))

		// Alice cannot reach Bob's episode either.
		_, err = svc.DownloadEpisode(ctxA, epB.ID)
		Expect(err).To(MatchError(model.ErrNotFound))
		Expect(mediaB.Hits()).To(Equal(int32(1)))
	})

	It("deletes a channel with its files and deletes a single episode with its file", func() {
		payload := []byte("deletable-audio")
		media := newFakeMedia(payload, "audio/mpeg")
		DeferCleanup(media.Close)
		feed := newFakeFeed(buildRSS("Delete Show", []feedEpisodeSpec{
			{GUID: "d1", Title: "One", MediaURL: media.URL("/d1.mp3"), MIME: "audio/mpeg"},
			{GUID: "d2", Title: "Two", MediaURL: media.URL("/d2.mp3"), MIME: "audio/mpeg"},
		}))
		DeferCleanup(feed.Close)

		channel, err := svc.CreateChannel(ctxA, feed.URL())
		Expect(err).ToNot(HaveOccurred())
		eps, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		ep1 := findEpisode(eps, "d1")
		ep2 := findEpisode(eps, "d2")
		Expect(ep1).ToNot(BeNil())
		Expect(ep2).ToNot(BeNil())

		got1, err := svc.DownloadEpisode(ctxA, ep1.ID)
		Expect(err).ToNot(HaveOccurred())
		ep1File := filepath.Join(storage, filepath.FromSlash(got1.LocalPath))
		Expect(ep1File).To(BeARegularFile())

		Expect(svc.DeleteEpisode(ctxA, ep1.ID)).To(Succeed())
		_, err = ds.PodcastEpisode().Get(ctxA, ep1.ID)
		Expect(err).To(MatchError(model.ErrNotFound))
		_, statErr := os.Stat(ep1File)
		Expect(os.IsNotExist(statErr)).To(BeTrue())
		remaining, err := svc.Episodes(ctxA, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(remaining).To(HaveLen(1))
		Expect(remaining[0].ID).To(Equal(ep2.ID))

		// Deleting the channel removes the rest and its directory.
		_, err = svc.DownloadEpisode(ctxA, ep2.ID)
		Expect(err).ToNot(HaveOccurred())
		channelDir := filepath.Join(storage, testUserA, channel.ID)
		Expect(channelDir).To(BeADirectory())
		Expect(svc.DeleteChannel(ctxA, channel.ID)).To(Succeed())

		channels, err := svc.Channels(ctxA, "")
		Expect(err).ToNot(HaveOccurred())
		Expect(channels).To(BeEmpty())
		all, err := ds.PodcastEpisode().GetAllByChannel(sysCtx, channel.ID)
		Expect(err).ToNot(HaveOccurred())
		Expect(all).To(BeEmpty())
		_, statErr = os.Stat(channelDir)
		Expect(os.IsNotExist(statErr)).To(BeTrue())
	})

	It("RefreshAll refreshes every user's channels and continues after a bad feed", func() {
		mediaA := newFakeMedia([]byte("a"), "audio/mpeg")
		DeferCleanup(mediaA.Close)
		mediaB := newFakeMedia([]byte("b"), "audio/mpeg")
		DeferCleanup(mediaB.Close)
		feedA := newFakeFeed(buildRSS("A Show", []feedEpisodeSpec{
			{GUID: "a1", Title: "A1", MediaURL: mediaA.URL("/a1.mp3")},
		}))
		DeferCleanup(feedA.Close)
		feedB := newFakeFeed(buildRSS("B Show", []feedEpisodeSpec{
			{GUID: "b1", Title: "B1", MediaURL: mediaB.URL("/b1.mp3")},
		}))
		DeferCleanup(feedB.Close)

		chA, err := svc.CreateChannel(ctxA, feedA.URL())
		Expect(err).ToNot(HaveOccurred())
		chB, err := svc.CreateChannel(ctxB, feedB.URL())
		Expect(err).ToNot(HaveOccurred())

		feedA.setBody(buildRSS("A Show", []feedEpisodeSpec{
			{GUID: "a1", Title: "A1", MediaURL: mediaA.URL("/a1.mp3")},
			{GUID: "a2", Title: "A2", MediaURL: mediaA.URL("/a2.mp3")},
		}))
		feedB.setBody(buildRSS("B Show", []feedEpisodeSpec{
			{GUID: "b1", Title: "B1", MediaURL: mediaB.URL("/b1.mp3")},
			{GUID: "b2", Title: "B2", MediaURL: mediaB.URL("/b2.mp3")},
		}))
		Expect(svc.RefreshAll(sysCtx)).To(Succeed())
		Expect(episodeCount(ctxA, svc, chA.ID)).To(Equal(2))
		Expect(episodeCount(ctxB, svc, chB.ID)).To(Equal(2))

		// A broken feed for Alice must not prevent Bob's feed from updating.
		feedA.setInvalid()
		feedB.setBody(buildRSS("B Show", []feedEpisodeSpec{
			{GUID: "b1", Title: "B1", MediaURL: mediaB.URL("/b1.mp3")},
			{GUID: "b2", Title: "B2", MediaURL: mediaB.URL("/b2.mp3")},
			{GUID: "b3", Title: "B3", MediaURL: mediaB.URL("/b3.mp3")},
		}))
		Expect(svc.RefreshAll(sysCtx)).To(Succeed())
		Expect(episodeCount(ctxA, svc, chA.ID)).To(Equal(2), "invalid feed keeps Alice's episodes")
		Expect(episodeCount(ctxB, svc, chB.ID)).To(Equal(3))
	})
})

func episodeGUIDs(eps model.PodcastEpisodes) []string {
	out := make([]string, 0, len(eps))
	for i := range eps {
		out = append(out, eps[i].GUID)
	}
	return out
}

func episodeCount(ctx context.Context, svc *Service, channelID string) int {
	GinkgoHelper()
	eps, err := svc.Episodes(ctx, channelID)
	Expect(err).ToNot(HaveOccurred())
	return len(eps)
}

func mustPort(rawURL string) string {
	// rawURL looks like http://127.0.0.1:1234; return the ":1234" suffix.
	idx := len("http://127.0.0.1")
	return rawURL[idx:]
}
