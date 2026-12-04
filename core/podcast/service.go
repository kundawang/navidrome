package podcast

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/request"
)

// StorageDir is the folder (under the configured DataFolder) that holds downloaded episodes,
// laid out as StorageDir/<userID>/<channelID>/<episodeID><ext>.
const StorageDir = "podcasts"

// Service implements the podcast use cases: subscribing, periodic/on-demand refresh with
// GUID-deduplicated reconciliation, listing, deletion and per-subscriber episode downloads.
type Service struct {
	ds          model.DataStore
	feedClient  *http.Client
	downloadCli *http.Client
	rootDir     string

	// channelLocks serializes refreshes of the same channel within this process, so concurrent
	// manual and scheduled refreshes cannot interleave their reconcile writes.
	channelLocks sync.Map // map[string]*sync.Mutex
}

// Option customizes a Service, mainly for tests with fake feeds and temporary storage.
type Option func(*Service)

// WithFeedClient replaces the client used to fetch feed documents.
func WithFeedClient(c *http.Client) Option {
	return func(s *Service) { s.feedClient = c }
}

// WithDownloadClient replaces the client used to download episode media.
func WithDownloadClient(c *http.Client) Option {
	return func(s *Service) { s.downloadCli = c }
}

// WithHTTPClient uses one client for both feed and episode fetches.
func WithHTTPClient(c *http.Client) Option {
	return func(s *Service) {
		s.feedClient = c
		s.downloadCli = c
	}
}

// WithStorageRoot overrides the directory downloaded files are stored under.
func WithStorageRoot(dir string) Option {
	return func(s *Service) { s.rootDir = dir }
}

// NewService builds the production service. Outbound requests use the strict SSRF-guarded clients;
// the operator may widen the guard with conf.Server().Podcast.AllowedCIDRs (trusted internal feeds
// or local fake-feed tests). Tests inject their own clients and storage root via options.
func NewService(ds model.DataStore, opts ...Option) *Service {
	allowed := parseAllowedCIDRs(conf.Server().Podcast.AllowedCIDRs)
	for _, bad := range invalidAllowedCIDRs(conf.Server().Podcast.AllowedCIDRs) {
		log.Warn(context.Background(), "Podcast: ignoring invalid AllowedCIDRs entry", "cidr", bad)
	}
	s := &Service{
		ds:          ds,
		feedClient:  newFeedClient(allowed...),
		downloadCli: newDownloadClient(allowed...),
		rootDir:     filepath.Join(conf.Server().DataFolder.String(), StorageDir),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// CreateChannel subscribes the context user to feedURL. A repeated subscription to the same feed
// returns the existing channel instead of creating a duplicate. The first refresh runs synchronously
// so the client sees metadata immediately; a refresh failure is recorded on the channel but does not
// fail the subscription (the scheduled refresh retries later).
func (s *Service) CreateChannel(ctx context.Context, feedURL string) (*model.PodcastChannel, error) {
	u, err := validateURL(feedURL)
	if err != nil {
		return nil, err
	}
	user, ok := request.UserFrom(ctx)
	if !ok || user.ID == "" {
		return nil, model.ErrNotAuthorized
	}
	feedURL = u.String()

	if existing, err := s.ds.PodcastChannel().GetByFeedURL(ctx, feedURL); err == nil {
		return existing, nil
	} else if !errors.Is(err, model.ErrNotFound) {
		return nil, err
	}

	channel := &model.PodcastChannel{
		UserID:  user.ID,
		FeedURL: feedURL,
		Status:  model.PodcastStatusNew,
	}
	if err := s.ds.PodcastChannel().Put(ctx, channel); err != nil {
		return nil, err
	}
	if err := s.SyncChannel(ctx, channel.ID); err != nil {
		log.Warn(ctx, "Podcast: initial feed refresh failed", "channel", channel.ID, "feed", feedURL, err)
	}
	return channel, nil
}

// Channels returns the visible channels: one when id is set (ownership-checked), otherwise all
// channels owned by the context user (or every channel in a headless/system context).
func (s *Service) Channels(ctx context.Context, id string) (model.PodcastChannels, error) {
	if id != "" {
		channel, err := s.ds.PodcastChannel().Get(ctx, id)
		if err != nil {
			return nil, err
		}
		return model.PodcastChannels{*channel}, nil
	}
	return s.ds.PodcastChannel().GetAll(ctx, model.QueryOptions{Sort: "created_at", Order: "asc"})
}

// Episodes returns the channel's episodes, newest publication first.
func (s *Service) Episodes(ctx context.Context, channelID string) (model.PodcastEpisodes, error) {
	return s.ds.PodcastEpisode().GetAllByChannel(ctx, channelID,
		model.QueryOptions{Sort: "pub_date", Order: "desc"})
}

// NewestEpisodes returns the most recently published episodes across the context user's channels.
func (s *Service) NewestEpisodes(ctx context.Context, count int) (model.PodcastEpisodes, error) {
	return s.ds.PodcastEpisode().GetNewest(ctx, count)
}

// RefreshAll refreshes every channel in the store. It is used by the periodic scheduler, which runs
// in a system context without a logged-in user and therefore sees all subscriptions.
func (s *Service) RefreshAll(ctx context.Context) error {
	channels, err := s.ds.PodcastChannel().GetAll(ctx)
	if err != nil {
		return fmt.Errorf("listing podcast channels: %w", err)
	}
	if len(channels) == 0 {
		log.Debug(ctx, "Podcast: no subscriptions to refresh")
		return nil
	}
	log.Info(ctx, "Podcast: refreshing subscribed feeds", "channels", len(channels))
	failed := 0
	for i := range channels {
		if err := s.SyncChannel(ctx, channels[i].ID); err != nil {
			failed++
		}
	}
	if failed > 0 {
		log.Warn(ctx, "Podcast: some feeds failed to refresh; existing episodes were kept",
			"failed", failed, "total", len(channels))
	}
	return nil
}

// SyncChannel fetches one feed and reconciles its episodes. The feed is fully fetched and parsed
// before any database write, so an invalid feed, timeout or blocked redirect leaves the previous
// episode set untouched.
func (s *Service) SyncChannel(ctx context.Context, channelID string) error {
	unlock := s.lockChannel(channelID)
	defer unlock()

	channel, err := s.ds.PodcastChannel().Get(ctx, channelID)
	if err != nil {
		return err
	}

	feed, err := s.fetchFeed(ctx, channel.FeedURL)
	if err != nil {
		log.Warn(ctx, "Podcast: feed refresh failed, keeping existing episodes",
			"channel", channelID, "feed", channel.FeedURL, err)
		s.markChannelError(ctx, channelID, err)
		return err
	}

	episodes := make(model.PodcastEpisodes, 0, len(feed.Episodes))
	for _, item := range feed.Episodes {
		episodes = append(episodes, model.PodcastEpisode{
			UserID:      channel.UserID,
			ChannelID:   channel.ID,
			GUID:        item.StableGUID(),
			Title:       item.Title,
			Description: item.Description,
			Link:        item.Link,
			URL:         item.EnclosureURL,
			MimeType:    item.EnclosureType,
			PubDate:     item.PubDate,
			Duration:    item.Duration,
			BytesTotal:  item.EnclosureLength,
		})
	}

	refreshedAt := time.Now()
	var removed model.PodcastEpisodes
	err = s.ds.WithTxRetry(ctx, func(ctx context.Context, tx model.DataStore) error {
		var reconcileErr error
		removed, reconcileErr = tx.PodcastEpisode().Reconcile(ctx, channelID, episodes)
		if reconcileErr != nil {
			return reconcileErr
		}
		return tx.PodcastChannel().UpdateSync(ctx, channelID, model.PodcastSyncFields{
			Title:           feed.Title,
			Description:     feed.Description,
			Link:            feed.Link,
			ImageURL:        feed.ImageURL,
			Status:          model.PodcastStatusCompleted,
			ErrorMessage:    "",
			LastRefreshedAt: &refreshedAt,
		})
	}, "podcast refresh")
	if err != nil {
		log.Error(ctx, "Podcast: persisting refreshed feed failed", "channel", channelID, err)
		s.markChannelError(ctx, channelID, err)
		return err
	}

	s.removeEpisodeFiles(ctx, removed)
	log.Debug(ctx, "Podcast: feed refreshed", "channel", channelID,
		"episodes", len(episodes), "removed", len(removed))
	return nil
}

// DeleteChannel removes a subscription, its episodes and the downloaded files in the subscriber's
// directory. Ownership is enforced by the repository against the context user.
func (s *Service) DeleteChannel(ctx context.Context, channelID string) error {
	channel, err := s.ds.PodcastChannel().Get(ctx, channelID)
	if err != nil {
		return err
	}
	if err := s.ds.WithTxRetry(ctx, func(ctx context.Context, tx model.DataStore) error {
		if _, err := tx.PodcastEpisode().DeleteByChannel(ctx, channelID); err != nil {
			return err
		}
		return tx.PodcastChannel().Delete(ctx, channelID)
	}, "podcast delete channel"); err != nil {
		return err
	}

	dir := filepath.Join(s.rootDir, channel.UserID, channel.ID)
	if err := os.RemoveAll(dir); err != nil && !os.IsNotExist(err) {
		log.Warn(ctx, "Podcast: could not remove channel download directory", "dir", dir, err)
	}
	return nil
}

// DeleteEpisode removes one episode and its downloaded file.
func (s *Service) DeleteEpisode(ctx context.Context, episodeID string) error {
	episode, err := s.ds.PodcastEpisode().Delete(ctx, episodeID)
	if err != nil {
		return err
	}
	s.removeEpisodeFiles(ctx, model.PodcastEpisodes{*episode})
	return nil
}

// DownloadEpisode fetches the episode enclosure into the subscribing user's storage area and records
// the local path. The episode's ownership is checked by the repository, and the enclosure fetch uses
// the same SSRF guard as feed fetches. A completed episode with an intact file is returned without
// re-downloading.
func (s *Service) DownloadEpisode(ctx context.Context, episodeID string) (*model.PodcastEpisode, error) {
	episode, err := s.ds.PodcastEpisode().Get(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	if episode.Status == model.PodcastStatusCompleted && episode.LocalPath != "" {
		if abs, pathErr := s.resolveStoragePath(episode.LocalPath); pathErr == nil {
			if info, statErr := os.Stat(abs); statErr == nil && !info.IsDir() && info.Size() > 0 {
				return episode, nil
			}
		}
	}

	if err := s.ds.PodcastEpisode().UpdateDownload(ctx, episode.ID,
		model.PodcastStatusDownloading, episode.LocalPath, 0, ""); err != nil {
		return nil, err
	}

	mediaURL, err := validateURL(episode.URL)
	if err != nil {
		s.recordDownloadError(ctx, episode, err)
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL.String(), nil)
	if err != nil {
		s.recordDownloadError(ctx, episode, err)
		return nil, err
	}
	resp, err := s.downloadCli.Do(req)
	if err != nil {
		s.recordDownloadError(ctx, episode, err)
		return nil, fmt.Errorf("downloading podcast episode: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("episode server returned HTTP %d", resp.StatusCode)
		s.recordDownloadError(ctx, episode, err)
		return nil, err
	}

	ext := episodeExtension(resp.Header.Get("Content-Type"), mediaURL.Path, episode.MimeType)
	relPath := filepath.ToSlash(filepath.Join(episode.UserID, episode.ChannelID, episode.ID+ext))
	absPath, err := s.resolveStoragePath(relPath)
	if err != nil {
		s.recordDownloadError(ctx, episode, err)
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
		s.recordDownloadError(ctx, episode, err)
		return nil, fmt.Errorf("creating podcast storage directory: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(absPath), ".episode-*")
	if err != nil {
		s.recordDownloadError(ctx, episode, err)
		return nil, fmt.Errorf("creating temporary episode file: %w", err)
	}
	tmpName := tmp.Name()
	written, copyErr := io.Copy(tmp, resp.Body)
	if copyErr != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		s.recordDownloadError(ctx, episode, copyErr)
		return nil, fmt.Errorf("writing episode file: %w", copyErr)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		s.recordDownloadError(ctx, episode, err)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		s.recordDownloadError(ctx, episode, err)
		return nil, err
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		_ = os.Remove(tmpName)
		s.recordDownloadError(ctx, episode, err)
		return nil, fmt.Errorf("storing episode file: %w", err)
	}

	if err := s.ds.PodcastEpisode().UpdateDownload(ctx, episode.ID,
		model.PodcastStatusCompleted, relPath, written, ""); err != nil {
		return nil, err
	}
	episode.Status = model.PodcastStatusCompleted
	episode.LocalPath = relPath
	episode.BytesDownloaded = written
	return episode, nil
}

func (s *Service) fetchFeed(ctx context.Context, rawURL string) (*Feed, error) {
	u, err := validateURL(rawURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.feedClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching feed %s: %w", u.String(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("feed server returned HTTP %d for %s", resp.StatusCode, u.String())
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading feed response: %w", err)
	}
	if int64(len(body)) > maxFeedBytes {
		return nil, errors.New("feed document exceeds the size limit")
	}
	feed, err := ParseFeed(body)
	if err != nil {
		return nil, err
	}
	resolveFeedURLs(feed, u)
	return feed, nil
}

func (s *Service) markChannelError(ctx context.Context, channelID string, cause error) {
	msg := truncateMessage(cause.Error(), 500)
	err := s.ds.PodcastChannel().UpdateSync(ctx, channelID, model.PodcastSyncFields{
		Status:       model.PodcastStatusError,
		ErrorMessage: msg,
	})
	if err != nil {
		log.Warn(ctx, "Podcast: could not record refresh error on channel", "channel", channelID, err)
	}
}

func (s *Service) recordDownloadError(ctx context.Context, episode *model.PodcastEpisode, cause error) {
	msg := truncateMessage(cause.Error(), 500)
	if err := s.ds.PodcastEpisode().UpdateDownload(ctx, episode.ID,
		model.PodcastStatusError, episode.LocalPath, 0, msg); err != nil {
		log.Warn(ctx, "Podcast: could not record download error", "episode", episode.ID, err)
	}
	log.Warn(ctx, "Podcast: episode download failed", "episode", episode.ID, "url", episode.URL, cause)
}

func (s *Service) lockChannel(channelID string) func() {
	value, _ := s.channelLocks.LoadOrStore(channelID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// resolveStoragePath joins a database-stored relative path to the storage root and guarantees the
// result stays inside it, so a manipulated LocalPath cannot escape the subscriber area.
func (s *Service) resolveStoragePath(relPath string) (string, error) {
	relPath = filepath.FromSlash(strings.TrimSpace(relPath))
	if relPath == "" || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("invalid podcast storage path %q", relPath)
	}
	abs := filepath.Join(s.rootDir, filepath.Clean(relPath))
	relToRoot, err := filepath.Rel(s.rootDir, abs)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("podcast storage path escapes root: %q", relPath)
	}
	return abs, nil
}

func (s *Service) removeEpisodeFiles(ctx context.Context, episodes model.PodcastEpisodes) {
	for i := range episodes {
		rel := episodes[i].LocalPath
		if rel == "" {
			continue
		}
		abs, err := s.resolveStoragePath(rel)
		if err != nil {
			log.Warn(ctx, "Podcast: refusing to remove out-of-root file", "path", rel, err)
			continue
		}
		if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
			log.Warn(ctx, "Podcast: could not remove downloaded episode file", "path", abs, err)
		}
	}
}

func resolveFeedURLs(feed *Feed, base *url.URL) {
	resolve := func(raw string) string {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return ""
		}
		u, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		return base.ResolveReference(u).String()
	}
	feed.Link = resolve(feed.Link)
	feed.ImageURL = resolve(feed.ImageURL)
	for i := range feed.Episodes {
		ep := &feed.Episodes[i]
		ep.Link = resolve(ep.Link)
		ep.ImageURL = resolve(ep.ImageURL)
		ep.EnclosureURL = resolve(ep.EnclosureURL)
	}
}

func episodeExtension(contentType, urlPath, mime string) string {
	if ext := strings.ToLower(filepath.Ext(urlPath)); isAudioExtension(ext) {
		return ext
	}
	if ext := strings.ToLower(filepath.Ext(mime)); isAudioExtension(ext) {
		return ext
	}
	mediaType := strings.ToLower(strings.Split(contentType, ";")[0])
	mediaType = strings.TrimSpace(mediaType)
	switch mediaType {
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return ".m4a"
	case "audio/aac", "audio/aacp":
		return ".aac"
	case "audio/ogg", "application/ogg":
		return ".ogg"
	case "audio/opus":
		return ".opus"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "video/mp4":
		return ".mp4"
	default:
		return ".audio"
	}
}

func isAudioExtension(ext string) bool {
	switch ext {
	case ".mp3", ".m4a", ".aac", ".ogg", ".opus", ".wav", ".flac", ".mp4", ".webm":
		return true
	default:
		return false
	}
}

func truncateMessage(msg string, max int) string {
	msg = strings.ReplaceAll(msg, "\n", " ")
	if len(msg) <= max {
		return msg
	}
	return msg[:max]
}
