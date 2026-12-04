package podcast

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/navidrome/navidrome/utils/httpclient"
	"github.com/navidrome/navidrome/utils/netguard"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("validateURL", func() {
	DescribeTable("accepts absolute http(s) URLs",
		func(raw string) {
			u, err := validateURL(raw)
			Expect(err).ToNot(HaveOccurred())
			Expect(u.Scheme).To(SatisfyAny(Equal("http"), Equal("https")))
			Expect(u.Host).ToNot(BeEmpty())
		},
		Entry("https", "https://example.com/feed.xml"),
		Entry("http with port", "http://feed.example.com:8080/rss"),
		Entry("uppercase scheme", "HTTPS://Example.COM/Feed"),
	)

	DescribeTable("rejects unsafe or malformed URLs",
		func(raw string) {
			_, err := validateURL(raw)
			Expect(err).To(MatchError(ContainSubstring("unsafe podcast URL")))
		},
		Entry("empty", ""),
		Entry("file scheme", "file:///etc/passwd"),
		Entry("gopher scheme", "gopher://127.0.0.1:1234/_x"),
		Entry("javascript scheme", "javascript:alert(1)"),
		Entry("no host", "http:///path"),
		Entry("garbage", "://not a url"),
	)
})

var _ = Describe("parseAllowedCIDRs", func() {
	It("parses CIDRs and bare IPs and ignores invalid entries", func() {
		prefixes := parseAllowedCIDRs("127.0.0.0/8, ::1/128, 10.0.0.1, garbage,")
		Expect(prefixes).To(HaveLen(3))
		Expect(prefixes[0].String()).To(Equal("127.0.0.0/8"))
		Expect(prefixes[1].String()).To(Equal("::1/128"))
		Expect(prefixes[2].String()).To(Equal("10.0.0.1/32"))
		Expect(invalidAllowedCIDRs("127.0.0.0/8, nope")).To(ConsistOf("nope"))
		Expect(parseAllowedCIDRs("")).To(BeEmpty())
	})
})

var _ = Describe("guarded fetch clients", func() {
	var (
		hits   atomic.Int32
		target *httptest.Server
	)

	BeforeEach(func() {
		hits.Store(0)
		target = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte("secret-internal-bytes"))
		}))
		DeferCleanup(target.Close)
	})

	It("blocks a redirect from an allowed loopback feed to another loopback address", func() {
		// Only 127.0.0.1/32 is allowed for the feed server; the redirect rewrites the host to
		// 127.0.0.2, which the dial guard refuses.
		client := newTestGuardedClient(5*time.Second, netip.MustParsePrefix("127.0.0.1/32"))
		redirector := httptest.NewServer(http.RedirectHandler(
			strings.Replace(target.URL, "127.0.0.1", "127.0.0.2", 1), http.StatusFound))
		DeferCleanup(redirector.Close)

		_, err := client.Get(redirector.URL)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(netguard.ErrPrivateAddress.Error()))
		Expect(hits.Load()).To(BeZero())
	})

	It("blocks redirects to cloud metadata and private addresses after an allowed local feed hop", func() {
		// The fake redirector itself is on loopback and allowed; the redirect targets are not.
		// The no-proxy test client makes the dial guard the sole enforcement point.
		client := newTestGuardedClient(5*time.Second, netip.MustParsePrefix("127.0.0.1/32"))
		for _, targetURL := range []string{
			"http://169.254.169.254/latest/meta-data/",
			"http://10.0.0.1/admin",
			"http://[::1]/",
		} {
			redirector := httptest.NewServer(http.RedirectHandler(targetURL, http.StatusFound))
			_, err := client.Get(redirector.URL)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(netguard.ErrPrivateAddress.Error()))
			redirector.Close()
		}
	})

	It("refuses a redirect to a non-http scheme via CheckRedirect", func() {
		client := newTestGuardedClient(5*time.Second, netip.MustParsePrefix("127.0.0.1/32"))
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		}))
		DeferCleanup(redirector.Close)

		_, err := client.Get(redirector.URL)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unsupported scheme"))
	})

	It("fetches a local fake feed when loopback is explicitly allowed", func() {
		client := httpclient.NewExternal(5*time.Second, netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
		resp, err := client.Get(target.URL + "/feed")
		Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(hits.Load()).To(Equal(int32(1)))
	})
})
