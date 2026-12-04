package subsonic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/navidrome/navidrome/core/podcast"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/server/subsonic/responses"
	"github.com/navidrome/navidrome/utils/req"
)

// podcastService is the subset of core/podcast.Service the Subsonic controllers use.
type podcastService interface {
	CreateChannel(ctx context.Context, feedURL string) (*model.PodcastChannel, error)
	Channels(ctx context.Context, id string) (model.PodcastChannels, error)
	Episodes(ctx context.Context, channelID string) (model.PodcastEpisodes, error)
	NewestEpisodes(ctx context.Context, count int) (model.PodcastEpisodes, error)
	RefreshAll(ctx context.Context) error
	DeleteChannel(ctx context.Context, id string) error
	DeleteEpisode(ctx context.Context, id string) error
	DownloadEpisode(ctx context.Context, id string) (*model.PodcastEpisode, error)
}

// GetPodcasts implements getPodcasts: lists the caller's subscribed channels and, by default,
// their episodes. The optional id selects one channel and includeEpisodes=false omits episodes.
func (api *Router) GetPodcasts(r *http.Request) (*responses.Subsonic, error) {
	p := req.Params(r)
	ctx := r.Context()

	id, _ := p.String("id")
	includeEpisodes := p.BoolOr("includeEpisodes", true)

	channels, err := api.podcasts.Channels(ctx, id)
	if err != nil {
		return nil, mapPodcastError(err)
	}

	out := make([]responses.PodcastChannel, 0, len(channels))
	for i := range channels {
		channel := &channels[i]
		rc := responses.PodcastChannel{
			ID:               channel.ID,
			URL:              channel.FeedURL,
			Title:            channel.Title,
			Description:      channel.Description,
			OriginalImageURL: channel.ImageURL,
			Status:           channel.Status,
			ErrorMessage:     channel.ErrorMessage,
			LastDownload:     channel.LastRefreshedAt,
		}
		if includeEpisodes {
			episodes, err := api.podcasts.Episodes(ctx, channel.ID)
			if err != nil {
				return nil, mapPodcastError(err)
			}
			rc.Episode = mapPodcastEpisodes(episodes, false)
		}
		out = append(out, rc)
	}

	response := newResponse()
	response.Podcasts = &responses.Podcasts{Channel: out}
	return response, nil
}

// GetNewestPodcasts implements getNewestPodcasts: the most recently published episodes across the
// caller's subscriptions.
func (api *Router) GetNewestPodcasts(r *http.Request) (*responses.Subsonic, error) {
	p := req.Params(r)
	episodes, err := api.podcasts.NewestEpisodes(r.Context(), p.IntOr("count", 20))
	if err != nil {
		return nil, mapPodcastError(err)
	}
	response := newResponse()
	response.NewestPodcasts = &responses.NewestPodcasts{Episode: mapPodcastEpisodes(episodes, true)}
	return response, nil
}

// RefreshPodcasts implements refreshPodcasts: re-fetches the caller's feeds and reconciles the
// episode sets. Failed feeds keep their existing episodes.
func (api *Router) RefreshPodcasts(r *http.Request) (*responses.Subsonic, error) {
	if err := api.podcasts.RefreshAll(r.Context()); err != nil {
		return nil, mapPodcastError(err)
	}
	return newResponse(), nil
}

// CreatePodcastChannel implements createPodcastChannel: subscribes the authenticated user to url.
func (api *Router) CreatePodcastChannel(r *http.Request) (*responses.Subsonic, error) {
	p := req.Params(r)
	feedURL, err := p.String("url")
	if err != nil {
		return nil, err
	}
	if _, err := api.podcasts.CreateChannel(r.Context(), feedURL); err != nil {
		return nil, mapPodcastError(err)
	}
	return newResponse(), nil
}

// DeletePodcastChannel implements deletePodcastChannel: removes one of the caller's subscriptions
// together with its episodes and downloaded files.
func (api *Router) DeletePodcastChannel(r *http.Request) (*responses.Subsonic, error) {
	id, err := req.Params(r).String("id")
	if err != nil {
		return nil, err
	}
	if err := api.podcasts.DeleteChannel(r.Context(), id); err != nil {
		return nil, mapPodcastError(err)
	}
	return newResponse(), nil
}

// DeletePodcastEpisode implements deletePodcastEpisode: removes one of the caller's episodes and
// its downloaded file.
func (api *Router) DeletePodcastEpisode(r *http.Request) (*responses.Subsonic, error) {
	id, err := req.Params(r).String("id")
	if err != nil {
		return nil, err
	}
	if err := api.podcasts.DeleteEpisode(r.Context(), id); err != nil {
		return nil, mapPodcastError(err)
	}
	return newResponse(), nil
}

// DownloadPodcastEpisode implements downloadPodcastEpisode: triggers the server-side download of
// the episode enclosure into the subscribing user's storage area. The response is the usual empty
// Subsonic success; the episode's status/path are visible through getPodcasts.
func (api *Router) DownloadPodcastEpisode(r *http.Request) (*responses.Subsonic, error) {
	id, err := req.Params(r).String("id")
	if err != nil {
		return nil, err
	}
	if _, err := api.podcasts.DownloadEpisode(r.Context(), id); err != nil {
		return nil, mapPodcastError(err)
	}
	return newResponse(), nil
}

func mapPodcastEpisodes(episodes model.PodcastEpisodes, newest bool) []responses.PodcastEpisode {
	out := make([]responses.PodcastEpisode, 0, len(episodes))
	for i := range episodes {
		ep := &episodes[i]
		re := responses.PodcastEpisode{
			ID:              ep.ID,
			ChannelID:       ep.ChannelID,
			Title:           ep.Title,
			Description:     ep.Description,
			URL:             ep.URL,
			PublishDate:     ep.PubDate,
			Duration:        ep.Duration,
			BytesTotal:      ep.BytesTotal,
			BytesDownloaded: ep.BytesDownloaded,
			Status:          ep.Status,
			ErrorMessage:    ep.ErrorMessage,
			Path:            ep.LocalPath,
			Parent:          ep.ChannelID,
		}
		if newest {
			re.Type = "podcast"
		}
		if ep.Status == model.PodcastStatusCompleted && ep.LocalPath != "" {
			re.Size = ep.BytesDownloaded
			re.ContentType = ep.MimeType
			re.Suffix = strings.TrimPrefix(strings.ToLower(filepath.Ext(ep.LocalPath)), ".")
			re.IsDir = false
		}
		out = append(out, re)
	}
	return out
}

// mapPodcastError turns podcast-specific validation failures into parameter errors so the Subsonic
// error mapping reports them as a generic client error rather than an internal server error.
func mapPodcastError(err error) error {
	if errors.Is(err, podcast.ErrUnsafeURL) {
		return fmt.Errorf("%w: %s", req.ErrInvalidParam, err.Error())
	}
	return err
}
