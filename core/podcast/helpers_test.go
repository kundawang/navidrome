package podcast

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/navidrome/navidrome/utils/netguard"
)

// newTestGuardedClient builds an SSRF-guarded client with proxying disabled, so tests exercise the
// dial guard and redirect validation deterministically regardless of the machine's proxy env.
func newTestGuardedClient(timeout time.Duration, allowed ...netip.Prefix) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	dialer.Control = netguard.DialControl(allowed...)
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: checkRedirect}
}

// fakeFeed is a mutable httptest RSS server. The handler behavior is switched per scenario via
// setMode/setBody; requestCount counts all fetches.
type fakeFeed struct {
	server     *httptest.Server
	mu         sync.Mutex
	body       []byte
	status     int
	delay      time.Duration
	redirectTo string
	requestCnt atomic.Int32
}

func newFakeFeed(body []byte) *fakeFeed {
	f := &fakeFeed{body: body, status: http.StatusOK}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *fakeFeed) URL() string { return f.server.URL + "/feed.xml" }

func (f *fakeFeed) Close() { f.server.Close() }

func (f *fakeFeed) setBody(body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body = body
	f.redirectTo = ""
	f.status = http.StatusOK
	f.delay = 0
}

func (f *fakeFeed) setInvalid() {
	f.setBody([]byte("this is definitely not an RSS or Atom feed <<<"))
}

func (f *fakeFeed) setSlow(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = d
}

func (f *fakeFeed) setRedirect(target string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redirectTo = target
}

func (f *fakeFeed) requests() int32 { return f.requestCnt.Load() }

func (f *fakeFeed) handle(w http.ResponseWriter, r *http.Request) {
	f.requestCnt.Add(1)
	f.mu.Lock()
	body := f.body
	status := f.status
	delay := f.delay
	redirectTo := f.redirectTo
	f.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	if redirectTo != "" {
		http.Redirect(w, r, redirectTo, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// fakeMedia serves fixed episode bytes and counts downloads.
type fakeMedia struct {
	server *httptest.Server
	hits   atomic.Int32
	bytes  []byte
}

func newFakeMedia(content []byte, contentType string) *fakeMedia {
	m := &fakeMedia{bytes: content}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		m.hits.Add(1)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content)
	}))
	return m
}

func (m *fakeMedia) Close()                 { m.server.Close() }
func (m *fakeMedia) URL(path string) string { return m.server.URL + path }
func (m *fakeMedia) Hits() int32            { return m.hits.Load() }

type feedEpisodeSpec struct {
	GUID        string
	Title       string
	Description string
	PubDate     string
	Duration    string
	MediaURL    string
	MIME        string
	Length      string
}

// buildRSS renders an RSS 2.0 feed with the given episodes. Empty fields are omitted.
func buildRSS(channelTitle string, episodes []feedEpisodeSpec) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd">` + "\n<channel>\n")
	b.WriteString("  <title>" + xmlEscape(channelTitle) + "</title>\n")
	b.WriteString("  <description>" + xmlEscape(channelTitle) + " feed</description>\n")
	b.WriteString("  <link>https://example.invalid/show</link>\n")
	b.WriteString("  <itunes:image href=\"https://example.invalid/cover.jpg\"/>\n")
	for _, ep := range episodes {
		b.WriteString("  <item>\n")
		if ep.GUID != "" {
			b.WriteString("    <guid>" + xmlEscape(ep.GUID) + "</guid>\n")
		}
		if ep.Title != "" {
			b.WriteString("    <title>" + xmlEscape(ep.Title) + "</title>\n")
		}
		if ep.Description != "" {
			b.WriteString("    <description>" + xmlEscape(ep.Description) + "</description>\n")
		}
		if ep.PubDate != "" {
			b.WriteString("    <pubDate>" + ep.PubDate + "</pubDate>\n")
		}
		if ep.Duration != "" {
			b.WriteString(`    <itunes:duration>` + ep.Duration + `</itunes:duration>` + "\n")
		}
		if ep.MediaURL != "" {
			mime := ep.MIME
			if mime == "" {
				mime = "audio/mpeg"
			}
			b.WriteString(fmt.Sprintf("    <enclosure url=%q type=%q length=%q/>\n", ep.MediaURL, mime, ep.Length))
		}
		b.WriteString("  </item>\n")
	}
	b.WriteString("</channel>\n</rss>\n")
	return []byte(b.String())
}

func xmlEscape(s string) string {
	repl := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return repl.Replace(s)
}
