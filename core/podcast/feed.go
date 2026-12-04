// Package podcast implements minimal per-user podcast subscriptions: it fetches RSS/Atom feeds
// from user-supplied URLs, keeps channel and episode metadata in the database, deduplicates episodes
// by stable GUID, and downloads episode media into the subscribing user's own storage area.
//
// All outbound HTTP goes through an SSRF-guarded client (see httpclient.NewExternal), so feed and
// enclosure URLs — including targets reached through redirects — cannot reach loopback, private,
// link-local or unspecified addresses unless an operator explicitly allows them.
package podcast

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Feed is the normalized representation of a parsed podcast feed.
type Feed struct {
	Title       string
	Description string
	Link        string
	ImageURL    string
	Episodes    []FeedEpisode
}

// FeedEpisode is one normalized feed item.
type FeedEpisode struct {
	GUID            string
	Title           string
	Description     string
	Link            string
	EnclosureURL    string
	EnclosureType   string
	EnclosureLength int64
	ImageURL        string
	PubDate         *time.Time
	Duration        int64 // seconds
}

// StableGUID returns the feed-provided stable identifier, falling back to the enclosure URL,
// link, or a hash of title and publication date when the feed gives no GUID.
func (e FeedEpisode) StableGUID() string {
	if g := strings.TrimSpace(e.GUID); g != "" {
		return g
	}
	if u := strings.TrimSpace(e.EnclosureURL); u != "" {
		return u
	}
	if l := strings.TrimSpace(e.Link); l != "" {
		return l
	}
	seed := e.Title + "|"
	if e.PubDate != nil {
		seed += e.PubDate.Format(time.RFC3339)
	}
	sum := md5.Sum([]byte(seed))
	return "navidrome-guid-" + hex.EncodeToString(sum[:])
}

// ParseFeed parses an RSS 2.0 (with iTunes extensions) or Atom feed document. It returns an error for
// anything that is not a recognizable feed, so callers can keep the previous episode set untouched.
func ParseFeed(data []byte) (*Feed, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var start xml.StartElement
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid feed XML: %w", err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			start = se
			break
		}
	}
	switch strings.ToLower(start.Name.Local) {
	case "rss":
		var doc rssDocument
		if err := xml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("invalid RSS feed: %w", err)
		}
		return doc.toFeed(), nil
	case "feed":
		var doc atomDocument
		if err := xml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("invalid Atom feed: %w", err)
		}
		return doc.toFeed(), nil
	default:
		return nil, fmt.Errorf("unsupported feed root element <%s>", start.Name.Local)
	}
}

var feedDateLayouts = []string{
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseFeedDate(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	for _, layout := range feedDateLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return &t
		}
	}
	return nil
}

// parseDuration accepts plain seconds ("3146") and clock forms ("MM:SS", "HH:MM:SS").
func parseDuration(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return sec
	}
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0
	}
	var total int64
	for _, p := range parts {
		n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || n < 0 {
			return 0
		}
		total = total*60 + n
	}
	return total
}

func parseLength(raw string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// --- RSS 2.0 + iTunes ---

type rssDocument struct {
	XMLName xml.Name   `xml:"rss"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title       string `xml:"title"`
	Description string `xml:"description"`
	Link        string `xml:"link"`
	// Image matches both the standard <image><url>…</url></image> and <itunes:image href="…"/>
	// because encoding/xml matches on the local name when the tag declares no namespace.
	Image *rssImage `xml:"image"`
	Items []rssItem `xml:"item"`
}

type rssImage struct {
	URL  string `xml:"url"`
	Href string `xml:"href,attr"` // itunes:image uses href
}

type rssItem struct {
	GUID           string        `xml:"guid"`
	Title          string        `xml:"title"`
	Description    string        `xml:"description"`
	ContentEncoded string        `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
	Link           string        `xml:"link"`
	PubDate        string        `xml:"pubDate"`
	Duration       string        `xml:"http://www.itunes.com/dtds/podcast-1.0.dtd duration"`
	Image          *rssImage     `xml:"image"`
	Enclosure      *rssEnclosure `xml:"enclosure"`
}

type rssEnclosure struct {
	URL    string `xml:"url,attr"`
	Type   string `xml:"type,attr"`
	Length string `xml:"length,attr"`
}

func (d rssDocument) toFeed() *Feed {
	c := d.Channel
	f := &Feed{
		Title:       strings.TrimSpace(c.Title),
		Description: strings.TrimSpace(c.Description),
		Link:        strings.TrimSpace(c.Link),
	}
	switch {
	case c.Image != nil && strings.TrimSpace(c.Image.Href) != "":
		f.ImageURL = strings.TrimSpace(c.Image.Href)
	case c.Image != nil && strings.TrimSpace(c.Image.URL) != "":
		f.ImageURL = strings.TrimSpace(c.Image.URL)
	}
	for _, item := range c.Items {
		ep := FeedEpisode{
			GUID:        strings.TrimSpace(item.GUID),
			Title:       strings.TrimSpace(item.Title),
			Description: firstNonEmpty(strings.TrimSpace(item.Description), strings.TrimSpace(item.ContentEncoded)),
			Link:        strings.TrimSpace(item.Link),
			PubDate:     parseFeedDate(item.PubDate),
			Duration:    parseDuration(item.Duration),
		}
		if item.Image != nil {
			ep.ImageURL = firstNonEmpty(strings.TrimSpace(item.Image.Href), strings.TrimSpace(item.Image.URL))
		}
		if item.Enclosure != nil {
			ep.EnclosureURL = strings.TrimSpace(item.Enclosure.URL)
			ep.EnclosureType = strings.TrimSpace(item.Enclosure.Type)
			ep.EnclosureLength = parseLength(item.Enclosure.Length)
		}
		f.Episodes = append(f.Episodes, ep)
	}
	return f
}

// --- Atom ---

type atomDocument struct {
	XMLName  xml.Name    `xml:"feed"`
	Title    string      `xml:"title"`
	Subtitle string      `xml:"subtitle"`
	Links    []atomLink  `xml:"link"`
	Icon     string      `xml:"icon"`
	Logo     string      `xml:"logo"`
	Entries  []atomEntry `xml:"entry"`
}

type atomLink struct {
	Href   string `xml:"href,attr"`
	Rel    string `xml:"rel,attr"`
	Type   string `xml:"type,attr"`
	Length string `xml:"length,attr"`
}

type atomEntry struct {
	ID        string     `xml:"id"`
	Title     string     `xml:"title"`
	Summary   string     `xml:"summary"`
	Content   string     `xml:"content"`
	Published string     `xml:"published"`
	Updated   string     `xml:"updated"`
	Links     []atomLink `xml:"link"`
}

func (d atomDocument) toFeed() *Feed {
	f := &Feed{
		Title:       strings.TrimSpace(d.Title),
		Description: strings.TrimSpace(d.Subtitle),
		ImageURL:    firstNonEmpty(strings.TrimSpace(d.Logo), strings.TrimSpace(d.Icon)),
	}
	for _, l := range d.Links {
		if l.Rel == "" || l.Rel == "alternate" {
			if f.Link == "" {
				f.Link = strings.TrimSpace(l.Href)
			}
		}
	}
	for _, e := range d.Entries {
		ep := FeedEpisode{
			GUID:        strings.TrimSpace(e.ID),
			Title:       strings.TrimSpace(e.Title),
			Description: firstNonEmpty(strings.TrimSpace(e.Summary), strings.TrimSpace(e.Content)),
			PubDate:     parseFeedDate(firstNonEmpty(e.Published, e.Updated)),
		}
		for _, l := range e.Links {
			switch l.Rel {
			case "enclosure":
				ep.EnclosureURL = strings.TrimSpace(l.Href)
				ep.EnclosureType = strings.TrimSpace(l.Type)
				ep.EnclosureLength = parseLength(l.Length)
			case "alternate", "":
				if ep.Link == "" {
					ep.Link = strings.TrimSpace(l.Href)
				}
			}
		}
		f.Episodes = append(f.Episodes, ep)
	}
	return f
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
