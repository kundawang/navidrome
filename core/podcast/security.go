package podcast

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/navidrome/navidrome/utils/httpclient"
)

const (
	// feedFetchTimeout bounds fetching a feed document; feeds are small and must fail fast.
	feedFetchTimeout = 20 * time.Second
	// episodeDownloadTimeout bounds a single episode media download.
	episodeDownloadTimeout = 10 * time.Minute
	// maxFeedBytes keeps a pathological or malicious feed document from exhausting memory.
	maxFeedBytes = 16 << 20
)

// ErrUnsafeURL is returned when a user-supplied URL is not an http(s) URL or points at a blocked
// internal target. The dial guard is the enforcement point for resolved IPs and redirects; this
// validation rejects non-HTTP schemes before any request is made.
var ErrUnsafeURL = errors.New("unsafe podcast URL")

// validateURL parses rawURL and requires an absolute http/https URL with a host. The actual
// private-address blocking happens in the guarded dialer, which also covers every redirect hop and
// DNS rebinding. allowed widens the dial guard (used by tests with local fake feeds).
func validateURL(rawURL string) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("%w: empty URL", ErrUnsafeURL)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsafeURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: scheme %q is not allowed", ErrUnsafeURL, u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrUnsafeURL)
	}
	return u, nil
}

// newFeedClient builds the SSRF-guarded client used for feed fetches. Every connection — including
// redirect targets — is checked against netguard's private/loopback/link-local blocklist.
func newFeedClient(allowed ...netip.Prefix) *http.Client {
	c := httpclient.NewExternal(feedFetchTimeout, allowed...)
	c.CheckRedirect = checkRedirect
	return c
}

// newDownloadClient builds the guarded client used for episode enclosure downloads.
func newDownloadClient(allowed ...netip.Prefix) *http.Client {
	c := httpclient.NewExternal(episodeDownloadTimeout, allowed...)
	c.CheckRedirect = checkRedirect
	return c
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect to unsupported scheme %q", req.URL.Scheme)
	}
	return nil
}

// parseAllowedCIDRs turns the comma-separated AllowedCIDRs config into prefixes for the dial guard.
// Bare IPs become single-host prefixes. Invalid entries are skipped so a typo never opens the guard
// beyond what the valid entries grant.
func parseAllowedCIDRs(raw string) []netip.Prefix {
	var prefixes []netip.Prefix
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if p, err := netip.ParsePrefix(entry); err == nil {
			prefixes = append(prefixes, p.Masked())
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			if p, perr := addr.Prefix(addr.BitLen()); perr == nil {
				prefixes = append(prefixes, p)
			}
			continue
		}
		// Logged by the caller context when a service is constructed; keep the parser pure.
		_ = entry
	}
	return prefixes
}

// invalidAllowedCIDRs returns the entries parseAllowedCIDRs could not use, for startup logging.
func invalidAllowedCIDRs(raw string) []string {
	var invalid []string
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue
		}
		if _, err := netip.ParseAddr(entry); err == nil {
			continue
		}
		invalid = append(invalid, entry)
	}
	return invalid
}
