package podcast

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const rssFeedV1 = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <title>Test Podcast</title>
    <description>A feed for tests</description>
    <link>https://example.com/podcast</link>
    <itunes:image href="https://example.com/cover.jpg"/>
    <item>
      <guid>ep-001</guid>
      <title>Episode One</title>
      <description>First episode</description>
      <link>https://example.com/ep1</link>
      <pubDate>Fri, 01 Dec 2026 10:00:00 +0000</pubDate>
      <itunes:duration>3146</itunes:duration>
      <enclosure url="https://media.example.com/ep1.mp3" type="audio/mpeg" length="1234567"/>
    </item>
    <item>
      <guid>ep-002</guid>
      <title>Episode Two</title>
      <content:encoded><![CDATA[<p>Second episode body</p>]]></content:encoded>
      <pubDate>Sat, 02 Dec 2026 11:30:00 GMT</pubDate>
      <itunes:duration>1:02:30</itunes:duration>
      <enclosure url="https://media.example.com/ep2.m4a" type="audio/mp4" length="999"/>
    </item>
  </channel>
</rss>`

const atomFeed = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Atom Show</title>
  <subtitle>Atom description</subtitle>
  <link href="https://atom.example.com/feed.xml" rel="self"/>
  <link href="https://atom.example.com" rel="alternate"/>
  <logo>https://atom.example.com/logo.png</logo>
  <entry>
    <id>tag:atom.example.com,2026:entry-1</id>
    <title>Atom Episode</title>
    <summary>Atom summary</summary>
    <published>2026-12-03T08:00:00Z</published>
    <link rel="enclosure" href="https://atom.example.com/e1.ogg" type="audio/ogg" length="42"/>
  </entry>
</feed>`

var _ = Describe("ParseFeed", func() {
	It("parses RSS channel and episode metadata with iTunes extensions", func() {
		feed, err := ParseFeed([]byte(rssFeedV1))
		Expect(err).ToNot(HaveOccurred())
		Expect(feed.Title).To(Equal("Test Podcast"))
		Expect(feed.Description).To(Equal("A feed for tests"))
		Expect(feed.Link).To(Equal("https://example.com/podcast"))
		Expect(feed.ImageURL).To(Equal("https://example.com/cover.jpg"))
		Expect(feed.Episodes).To(HaveLen(2))

		ep1 := feed.Episodes[0]
		Expect(ep1.StableGUID()).To(Equal("ep-001"))
		Expect(ep1.Title).To(Equal("Episode One"))
		Expect(ep1.Description).To(Equal("First episode"))
		Expect(ep1.EnclosureURL).To(Equal("https://media.example.com/ep1.mp3"))
		Expect(ep1.EnclosureType).To(Equal("audio/mpeg"))
		Expect(ep1.EnclosureLength).To(Equal(int64(1234567)))
		Expect(ep1.Duration).To(Equal(int64(3146)))
		Expect(ep1.PubDate).ToNot(BeNil())
		Expect(*ep1.PubDate).To(BeTemporally("==", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)))

		ep2 := feed.Episodes[1]
		Expect(ep2.Description).To(Equal("<p>Second episode body</p>"))
		Expect(ep2.Duration).To(Equal(int64(3750))) // 1:02:30
		Expect(ep2.PubDate).ToNot(BeNil())
		Expect(*ep2.PubDate).To(BeTemporally("==", time.Date(2026, 12, 2, 11, 30, 0, 0, time.UTC)))
	})

	It("parses Atom feeds and enclosures", func() {
		feed, err := ParseFeed([]byte(atomFeed))
		Expect(err).ToNot(HaveOccurred())
		Expect(feed.Title).To(Equal("Atom Show"))
		Expect(feed.Description).To(Equal("Atom description"))
		Expect(feed.Link).To(Equal("https://atom.example.com"))
		Expect(feed.ImageURL).To(Equal("https://atom.example.com/logo.png"))
		Expect(feed.Episodes).To(HaveLen(1))

		ep := feed.Episodes[0]
		Expect(ep.StableGUID()).To(Equal("tag:atom.example.com,2026:entry-1"))
		Expect(ep.Title).To(Equal("Atom Episode"))
		Expect(ep.EnclosureURL).To(Equal("https://atom.example.com/e1.ogg"))
		Expect(ep.EnclosureType).To(Equal("audio/ogg"))
		Expect(ep.EnclosureLength).To(Equal(int64(42)))
		Expect(ep.PubDate).ToNot(BeNil())
		Expect(*ep.PubDate).To(BeTemporally("==", time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)))
	})

	It("falls back to the enclosure URL when GUID is missing", func() {
		doc := `<?xml version="1.0"?><rss version="2.0"><channel><title>x</title>
<item><title>No GUID</title><enclosure url="https://media.example.com/no-guid.mp3" type="audio/mpeg"/></item>
</channel></rss>`
		feed, err := ParseFeed([]byte(doc))
		Expect(err).ToNot(HaveOccurred())
		Expect(feed.Episodes[0].StableGUID()).To(Equal("https://media.example.com/no-guid.mp3"))
	})

	It("derives a stable synthetic GUID when no identifier or enclosure exists", func() {
		doc := `<?xml version="1.0"?><rss version="2.0"><channel><title>x</title>
<item><title>Only Title</title><pubDate>Mon, 01 Dec 2026 10:00:00 +0000</pubDate></item>
<item><title>Only Title</title><pubDate>Mon, 01 Dec 2026 10:00:00 +0000</pubDate></item>
</channel></rss>`
		feed, err := ParseFeed([]byte(doc))
		Expect(err).ToNot(HaveOccurred())
		Expect(feed.Episodes[0].StableGUID()).To(Equal(feed.Episodes[1].StableGUID()))
		Expect(feed.Episodes[0].StableGUID()).To(HavePrefix("navidrome-guid-"))
	})

	DescribeTable("rejects documents that are not feeds",
		func(doc string) {
			_, err := ParseFeed([]byte(doc))
			Expect(err).To(HaveOccurred())
		},
		Entry("empty", ""),
		Entry("not XML", "this is not xml at all"),
		Entry("unknown root", `<?xml version="1.0"?><html><body>nope</body></html>`),
		Entry("truncated RSS", `<rss version="2.0"><channel><title>broken`),
	)

	DescribeTable("parses duration forms",
		func(raw string, expected int64) {
			doc := `<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>x</title>
<item><guid>g</guid><itunes:duration>` + raw + `</itunes:duration></item></channel></rss>`
			feed, err := ParseFeed([]byte(doc))
			Expect(err).ToNot(HaveOccurred())
			Expect(feed.Episodes[0].Duration).To(Equal(expected))
		},
		Entry("plain seconds", "2619", int64(2619)),
		Entry("mm:ss", "05:30", int64(330)),
		Entry("hh:mm:ss", "1:02:03", int64(3723)),
		Entry("garbage", "not-a-duration", int64(0)),
	)
})
