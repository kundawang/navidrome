package subsonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/navidrome/navidrome/core/auth"
	"github.com/navidrome/navidrome/core/podcast"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
	"github.com/navidrome/navidrome/persistence"
	"github.com/navidrome/navidrome/server/subsonic/responses"
	"github.com/navidrome/navidrome/utils/httpclient"
	"github.com/navidrome/navidrome/utils/req"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// podcastFeedServer is a mutable fake RSS feed plus a fake media server for handler tests.
type podcastFeedServer struct {
	feed      *httptest.Server
	media     *httptest.Server
	mediaHits atomic.Int32

	mu   sync.Mutex
	body []byte
}

func newPodcastFeedServer(body []byte, mediaPayload []byte) *podcastFeedServer {
	f := &podcastFeedServer{body: body}
	f.feed = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		b := f.body
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write(b)
	}))
	f.media = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mediaHits.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(mediaPayload)
	}))
	return f
}

func (f *podcastFeedServer) close()                   { f.feed.Close(); f.media.Close() }
func (f *podcastFeedServer) feedURL() string          { return f.feed.URL + "/feed.xml" }
func (f *podcastFeedServer) mediaURL(p string) string { return f.media.URL + p }
func (f *podcastFeedServer) setBody(b []byte) {
	f.mu.Lock()
	f.body = b
	f.mu.Unlock()
}

func podcastTestRSS(title string, eps []map[string]string) []byte {
	var b []byte
	b = append(b, []byte(`<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>`+title+`</title>`)...)
	for _, e := range eps {
		b = append(b, []byte("<item>")...)
		if g, ok := e["guid"]; ok {
			b = append(b, []byte("<guid>"+g+"</guid>")...)
		}
		if t, ok := e["title"]; ok {
			b = append(b, []byte("<title>"+t+"</title>")...)
		}
		if d, ok := e["pub"]; ok {
			b = append(b, []byte("<pubDate>"+d+"</pubDate>")...)
		}
		if dur, ok := e["dur"]; ok {
			b = append(b, []byte(`<itunes:duration>`+dur+`</itunes:duration>`)...)
		}
		if u, ok := e["url"]; ok {
			b = append(b, []byte(fmt.Sprintf(`<enclosure url=%q type="audio/mpeg" length="%d"/>`, u, len("MEDIA-PAYLOAD-BYTES")))...)
		}
		b = append(b, []byte("</item>")...)
	}
	b = append(b, []byte("</channel></rss>")...)
	return b
}

func podcastHandlerRequest(ctx context.Context, endpoint string, params ...string) *http.Request {
	q := url.Values{}
	for i := 0; i+1 < len(params); i += 2 {
		q.Set(params[i], params[i+1])
	}
	return httptest.NewRequestWithContext(ctx, http.MethodGet, "/"+endpoint+"?"+q.Encode(), nil)
}

var _ = Describe("Podcast Subsonic Handlers", func() {
	var (
		ds        model.DataStore
		api       *Router
		svc       *podcast.Service
		storage   string
		feedSrv   *podcastFeedServer
		adminCtx  context.Context
		userCtx   context.Context
		adminUser = model.User{ID: "pod-handler-admin", UserName: "podadmin", IsAdmin: true}
		regular   = model.User{ID: "pod-handler-user", UserName: "poduser"}
	)

	BeforeEach(func() {
		ctx := GinkgoT().Context()
		ds = persistence.New(db.Db())
		auth.Init(ctx, ds)
		storage = GinkgoT().TempDir()

		client := httpclient.NewExternal(30*time.Second,
			netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
		svc = podcast.NewService(ds, podcast.WithHTTPClient(client), podcast.WithStorageRoot(storage))
		api = &Router{ds: ds, podcasts: svc}

		Expect(ds.User().Put(ctx, &model.User{ID: adminUser.ID, UserName: adminUser.UserName,
			Name: "Pod Admin", NewPassword: "password", IsAdmin: true})).To(Succeed())
		Expect(ds.User().Put(ctx, &model.User{ID: regular.ID, UserName: regular.UserName,
			Name: "Pod User", NewPassword: "password"})).To(Succeed())

		adminCtx = request.WithUser(ctx, adminUser)
		userCtx = request.WithUser(ctx, regular)

		feedSrv = newPodcastFeedServer(podcastTestRSS("Handler Show", []map[string]string{
			{"guid": "h1", "title": "Handler Episode One", "pub": "Fri, 01 Dec 2026 10:00:00 +0000", "dur": "120",
				"url": ""},
		}), []byte("MEDIA-PAYLOAD-BYTES"))
		// Point the enclosure at the media server after construction.
		feedSrv.setBody(podcastTestRSS("Handler Show", []map[string]string{
			{"guid": "h1", "title": "Handler Episode One", "pub": "Fri, 01 Dec 2026 10:00:00 +0000", "dur": "120",
				"url": feedSrv.mediaURL("/h1.mp3")},
			{"guid": "h2", "title": "Handler Episode Two", "pub": "Sat, 02 Dec 2026 10:00:00 +0000", "dur": "90",
				"url": feedSrv.mediaURL("/h2.mp3")},
		}))
		DeferCleanup(feedSrv.close)
	})

	It("createPodcastChannel + getPodcasts map channels and episodes to the response shape", func() {
		res, err := api.CreatePodcastChannel(podcastHandlerRequest(adminCtx, "createPodcastChannel", "url", feedSrv.feedURL()))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(responses.StatusOK))

		res, err = api.GetPodcasts(podcastHandlerRequest(adminCtx, "getPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Podcasts).ToNot(BeNil())
		Expect(res.Podcasts.Channel).To(HaveLen(1))

		ch := res.Podcasts.Channel[0]
		Expect(ch.ID).ToNot(BeEmpty())
		Expect(ch.URL).To(Equal(feedSrv.feedURL()))
		Expect(ch.Title).To(Equal("Handler Show"))
		Expect(ch.Status).To(Equal(model.PodcastStatusCompleted))
		Expect(ch.OriginalImageURL).To(BeEmpty())
		Expect(ch.Episode).To(HaveLen(2))

		// Newest first by publication date.
		ep := ch.Episode[0]
		Expect(ep.ChannelID).To(Equal(ch.ID))
		Expect(ep.Title).To(Equal("Handler Episode Two"))
		Expect(ep.Duration).To(Equal(int64(90)))
		Expect(ep.PublishDate).ToNot(BeNil())
		Expect(ep.URL).To(Equal(feedSrv.mediaURL("/h2.mp3")))
		Expect(ch.Episode[1].Title).To(Equal("Handler Episode One"))

		// includeEpisodes=false returns the channel without episodes.
		res, err = api.GetPodcasts(podcastHandlerRequest(adminCtx, "getPodcasts",
			"id", ch.ID, "includeEpisodes", "false"))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Podcasts.Channel).To(HaveLen(1))
		Expect(res.Podcasts.Channel[0].Episode).To(BeEmpty())

		// getNewestPodcasts returns episodes with the podcast type marker and count limit.
		res, err = api.GetNewestPodcasts(podcastHandlerRequest(adminCtx, "getNewestPodcasts", "count", "1"))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.NewestPodcasts).ToNot(BeNil())
		Expect(res.NewestPodcasts.Episode).To(HaveLen(1))
		Expect(res.NewestPodcasts.Episode[0].Type).To(Equal("podcast"))
		Expect(res.NewestPodcasts.Episode[0].Title).To(Equal("Handler Episode Two"))
	})

	It("refreshPodcasts picks up feed updates and downloadPodcastEpisode reports completion", func() {
		_, err := api.CreatePodcastChannel(podcastHandlerRequest(adminCtx, "createPodcastChannel", "url", feedSrv.feedURL()))
		Expect(err).ToNot(HaveOccurred())

		feedSrv.setBody(podcastTestRSS("Handler Show", []map[string]string{
			{"guid": "h1", "title": "Handler Episode One", "pub": "Fri, 01 Dec 2026 10:00:00 +0000", "dur": "120",
				"url": feedSrv.mediaURL("/h1.mp3")},
			{"guid": "h2", "title": "Handler Episode Two Updated", "pub": "Sat, 02 Dec 2026 10:00:00 +0000", "dur": "95",
				"url": feedSrv.mediaURL("/h2.mp3")},
			{"guid": "h3", "title": "Handler Episode Three", "pub": "Sun, 03 Dec 2026 10:00:00 +0000", "dur": "60",
				"url": feedSrv.mediaURL("/h3.mp3")},
		}))
		res, err := api.RefreshPodcasts(podcastHandlerRequest(adminCtx, "refreshPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(responses.StatusOK))

		res, err = api.GetPodcasts(podcastHandlerRequest(adminCtx, "getPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		ch := res.Podcasts.Channel[0]
		Expect(ch.Episode).To(HaveLen(3))
		var ep1ID string
		for i := range ch.Episode {
			if ch.Episode[i].Title == "Handler Episode One" {
				ep1ID = ch.Episode[i].ID
			}
			if ch.Episode[i].Title == "Handler Episode Two Updated" {
				Expect(ch.Episode[i].Duration).To(Equal(int64(95)))
			}
		}
		Expect(ep1ID).ToNot(BeEmpty())

		// Download one episode through the Subsonic endpoint.
		res, err = api.DownloadPodcastEpisode(podcastHandlerRequest(adminCtx, "downloadPodcastEpisode", "id", ep1ID))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(responses.StatusOK))
		Expect(feedSrv.mediaHits.Load()).To(Equal(int32(1)))

		res, err = api.GetPodcasts(podcastHandlerRequest(adminCtx, "getPodcasts", "id", ch.ID))
		Expect(err).ToNot(HaveOccurred())
		downloaded := res.Podcasts.Channel[0].Episode
		var ep *responses.PodcastEpisode
		for i := range downloaded {
			if downloaded[i].ID == ep1ID {
				ep = &downloaded[i]
			}
		}
		Expect(ep).ToNot(BeNil())
		Expect(ep.Status).To(Equal(model.PodcastStatusCompleted))
		Expect(ep.Path).To(HaveSuffix(".mp3"))
		Expect(ep.Suffix).To(Equal("mp3"))
		Expect(ep.ContentType).To(Equal("audio/mpeg"))
		Expect(ep.Size).To(Equal(int64(len("MEDIA-PAYLOAD-BYTES"))))

		data, err := os.ReadFile(filepath.Join(storage, filepath.FromSlash(ep.Path)))
		Expect(err).ToNot(HaveOccurred())
		Expect(string(data)).To(Equal("MEDIA-PAYLOAD-BYTES"))

		// deletePodcastEpisode removes it; deletePodcastChannel removes the subscription.
		res, err = api.DeletePodcastEpisode(podcastHandlerRequest(adminCtx, "deletePodcastEpisode", "id", ep1ID))
		Expect(err).ToNot(HaveOccurred())
		res, err = api.GetPodcasts(podcastHandlerRequest(adminCtx, "getPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Podcasts.Channel[0].Episode).To(HaveLen(2))

		res, err = api.DeletePodcastChannel(podcastHandlerRequest(adminCtx, "deletePodcastChannel", "id", ch.ID))
		Expect(err).ToNot(HaveOccurred())
		res, err = api.GetPodcasts(podcastHandlerRequest(adminCtx, "getPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Podcasts.Channel).To(BeEmpty())
	})

	It("enforces per-user ownership on the handlers and validates parameters", func() {
		_, err := api.CreatePodcastChannel(podcastHandlerRequest(adminCtx, "createPodcastChannel", "url", feedSrv.feedURL()))
		Expect(err).ToNot(HaveOccurred())
		adminRes, err := api.GetPodcasts(podcastHandlerRequest(adminCtx, "getPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		chID := adminRes.Podcasts.Channel[0].ID
		epID := adminRes.Podcasts.Channel[0].Episode[len(adminRes.Podcasts.Channel[0].Episode)-1].ID

		// A regular user sees none of the admin's subscriptions.
		userRes, err := api.GetPodcasts(podcastHandlerRequest(userCtx, "getPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		Expect(userRes.Podcasts.Channel).To(BeEmpty())

		// Cross-user operations fail with not-found (mapped to Subsonic code 70 by sendError).
		_, err = api.DownloadPodcastEpisode(podcastHandlerRequest(userCtx, "downloadPodcastEpisode", "id", epID))
		Expect(err).To(MatchError(model.ErrNotFound))
		_, err = api.DeletePodcastChannel(podcastHandlerRequest(userCtx, "deletePodcastChannel", "id", chID))
		Expect(err).To(MatchError(model.ErrNotFound))
		_, err = api.DeletePodcastEpisode(podcastHandlerRequest(userCtx, "deletePodcastEpisode", "id", epID))
		Expect(err).To(MatchError(model.ErrNotFound))

		// Every authenticated user can create their own subscription.
		userFeed := newPodcastFeedServer(podcastTestRSS("User Show", []map[string]string{
			{"guid": "u1", "title": "User Episode", "url": ""},
		}), []byte("user-media"))
		DeferCleanup(userFeed.close)
		_, err = api.CreatePodcastChannel(podcastHandlerRequest(userCtx, "createPodcastChannel", "url", userFeed.feedURL()))
		Expect(err).ToNot(HaveOccurred())
		userRes, err = api.GetPodcasts(podcastHandlerRequest(userCtx, "getPodcasts"))
		Expect(err).ToNot(HaveOccurred())
		Expect(userRes.Podcasts.Channel).To(HaveLen(1))
		Expect(userRes.Podcasts.Channel[0].Title).To(Equal("User Show"))

		// Missing url is a missing-parameter error.
		_, err = api.CreatePodcastChannel(podcastHandlerRequest(adminCtx, "createPodcastChannel"))
		Expect(errors.Is(err, req.ErrMissingParam)).To(BeTrue())

		// Unsafe feed URLs are rejected as invalid parameters with the safety cause in the message.
		_, err = api.CreatePodcastChannel(podcastHandlerRequest(adminCtx, "createPodcastChannel", "url", "file:///etc/passwd"))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, req.ErrInvalidParam)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("unsafe podcast URL"))
	})

	It("serves the endpoints through the authenticated router in JSON and XML without 501", func() {
		router := api.routes()
		feedParam := url.QueryEscape(feedSrv.feedURL())

		do := func(target string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, target, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			return w
		}
		auth := "u=podadmin&p=password&v=1.16.1&c=podcast-test"

		w := do("/createPodcastChannel?" + auth + "&f=json&url=" + feedParam)
		Expect(w.Code).To(Equal(http.StatusOK))
		var created responses.JsonWrapper
		Expect(json.Unmarshal(w.Body.Bytes(), &created)).To(Succeed())
		Expect(created.Subsonic.Status).To(Equal(responses.StatusOK))
		Expect(created.Subsonic.Error).To(BeNil())

		w = do("/getPodcasts?" + auth + "&f=json")
		Expect(w.Code).To(Equal(http.StatusOK))
		var listed responses.JsonWrapper
		Expect(json.Unmarshal(w.Body.Bytes(), &listed)).To(Succeed())
		Expect(listed.Subsonic.Status).To(Equal(responses.StatusOK))
		Expect(listed.Subsonic.Podcasts.Channel).To(HaveLen(1))
		Expect(listed.Subsonic.Podcasts.Channel[0].Episode).To(HaveLen(2))

		// Default format is XML and uses the Subsonic podcast element names.
		w = do("/getPodcasts?" + auth)
		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(w.Header().Get("Content-Type")).To(ContainSubstring("application/xml"))
		body := w.Body.String()
		Expect(body).To(ContainSubstring("<podcasts>"))
		Expect(body).To(ContainSubstring(`<channel id="`))
		Expect(body).To(ContainSubstring("<episode "))
		Expect(body).To(ContainSubstring("Handler Episode Two"))

		// A wrong password is rejected by the auth middleware with Subsonic code 40 (HTTP 200
		// carries the Subsonic error body), proving the podcast routes sit behind authentication.
		w = do("/getPodcasts?u=podadmin&p=wrong-password&v=1.16.1&c=test&f=json")
		Expect(w.Code).To(Equal(http.StatusOK))
		var unauthorized responses.JsonWrapper
		Expect(json.Unmarshal(w.Body.Bytes(), &unauthorized)).To(Succeed())
		Expect(unauthorized.Subsonic.Status).To(Equal(responses.StatusFailed))
		Expect(unauthorized.Subsonic.Error.Code).To(Equal(responses.ErrorAuthenticationFail))
	})
})
