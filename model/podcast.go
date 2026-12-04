package model

import (
	"context"
	"time"
)

// Podcast sync and download states. They match the Subsonic PodcastStatus enumeration where possible.
const (
	PodcastStatusNew         = "new"
	PodcastStatusDownloading = "downloading"
	PodcastStatusCompleted   = "completed"
	PodcastStatusError       = "error"
	PodcastStatusSkipped     = "skipped"
)

// PodcastChannel is a user-subscribed RSS/Atom feed. Channels are personal: each row belongs to the
// user who created the subscription, and reads/writes are ownership-scoped.
type PodcastChannel struct {
	ID              string     `db:"id" json:"id"`
	UserID          string     `db:"user_id,noupdate" json:"userId"`
	FeedURL         string     `db:"feed_url" json:"feedUrl"`
	Title           string     `db:"title" json:"title"`
	Description     string     `db:"description" json:"description"`
	Link            string     `db:"link" json:"link"`
	ImageURL        string     `db:"image_url" json:"imageUrl"`
	Status          string     `db:"status" json:"status"`
	ErrorMessage    string     `db:"error_message" json:"errorMessage"`
	LastRefreshedAt *time.Time `db:"last_refreshed_at" json:"lastRefreshedAt,omitempty"`
	CreatedAt       time.Time  `db:"created_at,noupdate" json:"createdAt"`
	UpdatedAt       time.Time  `db:"updated_at" json:"updatedAt"`
}

// PodcastEpisode is one item of a channel, deduplicated by the feed's stable GUID within a channel.
// LocalPath is relative to the podcast storage root and is empty until the episode is downloaded.
type PodcastEpisode struct {
	ID              string     `db:"id" json:"id"`
	ChannelID       string     `db:"channel_id,noupdate" json:"channelId"`
	UserID          string     `db:"user_id,noupdate" json:"userId"`
	GUID            string     `db:"guid" json:"guid"`
	Title           string     `db:"title" json:"title"`
	Description     string     `db:"description" json:"description"`
	Link            string     `db:"link" json:"link"`
	URL             string     `db:"url" json:"url"`
	MimeType        string     `db:"mime_type" json:"mimeType"`
	PubDate         *time.Time `db:"pub_date" json:"pubDate,omitempty"`
	Duration        int64      `db:"duration" json:"duration"`
	BytesTotal      int64      `db:"bytes_total" json:"bytesTotal"`
	Status          string     `db:"status" json:"status"`
	ErrorMessage    string     `db:"error_message" json:"errorMessage"`
	LocalPath       string     `db:"local_path" json:"localPath,omitempty"`
	BytesDownloaded int64      `db:"bytes_downloaded" json:"bytesDownloaded"`
	DownloadedAt    *time.Time `db:"downloaded_at" json:"downloadedAt,omitempty"`
	CreatedAt       time.Time  `db:"created_at,noupdate" json:"createdAt"`
	UpdatedAt       time.Time  `db:"updated_at" json:"updatedAt"`
}

type PodcastChannels []PodcastChannel
type PodcastEpisodes []PodcastEpisode

// PodcastSyncFields holds the channel metadata replaced by a successful feed refresh.
type PodcastSyncFields struct {
	Title           string
	Description     string
	Link            string
	ImageURL        string
	Status          string
	ErrorMessage    string
	LastRefreshedAt *time.Time
}

type PodcastChannelRepository interface {
	CountAll(ctx context.Context, options ...QueryOptions) (int64, error)
	Get(ctx context.Context, id string) (*PodcastChannel, error)
	GetAll(ctx context.Context, options ...QueryOptions) (PodcastChannels, error)
	// GetByFeedURL returns the current user's channel subscribed to feedURL, or ErrNotFound.
	GetByFeedURL(ctx context.Context, feedURL string) (*PodcastChannel, error)
	Put(ctx context.Context, channel *PodcastChannel, colsToUpdate ...string) error
	// UpdateSync persists the result of a feed refresh.
	UpdateSync(ctx context.Context, id string, fields PodcastSyncFields) error
	// Delete removes the channel; ownership is enforced against the context user.
	Delete(ctx context.Context, id string) error
}

type PodcastEpisodeRepository interface {
	Get(ctx context.Context, id string) (*PodcastEpisode, error)
	GetAllByChannel(ctx context.Context, channelID string, options ...QueryOptions) (PodcastEpisodes, error)
	GetNewest(ctx context.Context, limit int) (PodcastEpisodes, error)
	// Reconcile aligns the channel's episode set with the parsed feed items, keyed by GUID.
	// Matching GUIDs keep their download state; new GUIDs are inserted; missing GUIDs are deleted.
	// It returns the deleted episodes (with their LocalPath) so the caller can remove their files.
	Reconcile(ctx context.Context, channelID string, episodes PodcastEpisodes) (PodcastEpisodes, error)
	// DeleteByChannel removes every episode of a channel and returns the deleted rows.
	DeleteByChannel(ctx context.Context, channelID string) (PodcastEpisodes, error)
	// UpdateDownload persists a download attempt's state.
	UpdateDownload(ctx context.Context, id, status, localPath string, bytesDownloaded int64, errMsg string) error
	// Delete removes one episode after an ownership check and returns the deleted row.
	Delete(ctx context.Context, id string) (*PodcastEpisode, error)
}
