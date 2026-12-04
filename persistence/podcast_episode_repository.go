package persistence

import (
	"context"
	"time"

	. "github.com/navidrome/navidrome/db/sqlb"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/id"
)

type podcastEpisodeRepository struct {
	sqlRepository
	ownership
}

func newPodcastEpisodeRepository(db DBTX) model.PodcastEpisodeRepository {
	r := newRepository[model.PodcastEpisode](db, "podcast_episode", tableConfig{
		sorts: map[string]SQL{
			"title":      "title",
			"pub_date":   "pub_date",
			"created_at": "created_at",
		},
	})
	return &podcastEpisodeRepository{sqlRepository: r, ownership: ownership{sqlRepository: r}}
}

func (r *podcastEpisodeRepository) Get(ctx context.Context, id string) (*model.PodcastEpisode, error) {
	sel := r.newSelect(ctx).Columns("*").Where(r.addRestriction(ctx, Eq{"id": id}))
	res, err := r.queryOne[model.PodcastEpisode](ctx, sel)
	if err != nil {
		return &res, err
	}
	return &res, nil
}

func (r *podcastEpisodeRepository) GetAllByChannel(ctx context.Context, channelID string, options ...model.QueryOptions) (model.PodcastEpisodes, error) {
	sel := r.newSelect(ctx, options...).Columns("*").
		Where(r.addRestriction(ctx, Eq{"channel_id": channelID}))
	return r.queryAll[model.PodcastEpisodes](ctx, sel)
}

func (r *podcastEpisodeRepository) GetNewest(ctx context.Context, limit int) (model.PodcastEpisodes, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	sel := r.newSelect(ctx).Columns("*").
		Where(r.addRestriction(ctx)).
		OrderBy("pub_date DESC", "created_at DESC").
		Limit(uint64(limit))
	return r.queryAll[model.PodcastEpisodes](ctx, sel)
}

// Reconcile upserts incoming episodes by GUID and deletes rows whose GUID is absent from the feed.
// It is meant to run inside the sync transaction: the caller fetches and parses the feed fully before
// calling it, so a failed fetch never reaches here and the previous episode set stays intact.
func (r *podcastEpisodeRepository) Reconcile(ctx context.Context, channelID string, episodes model.PodcastEpisodes) (model.PodcastEpisodes, error) {
	existing, err := r.queryAll[model.PodcastEpisodes](ctx,
		r.newSelect(ctx).Columns("*").Where(Eq{"channel_id": channelID}))
	if err != nil {
		return nil, err
	}
	byGUID := make(map[string]*model.PodcastEpisode, len(existing))
	for i := range existing {
		byGUID[existing[i].GUID] = &existing[i]
	}

	seen := make(map[string]struct{}, len(episodes))
	now := time.Now()
	for i := range episodes {
		ep := &episodes[i]
		ep.ChannelID = channelID
		seen[ep.GUID] = struct{}{}
		if old, ok := byGUID[ep.GUID]; ok {
			ep.ID = old.ID
			ep.CreatedAt = old.CreatedAt
			// Download state is owned by the download flow, not by feed metadata.
			ep.Status = old.Status
			ep.ErrorMessage = old.ErrorMessage
			ep.LocalPath = old.LocalPath
			ep.BytesDownloaded = old.BytesDownloaded
			ep.DownloadedAt = old.DownloadedAt
			ep.UpdatedAt = now
			upd := Update(r.tableName).SetMap(map[SQL]any{
				"title":       ep.Title,
				"description": ep.Description,
				"link":        ep.Link,
				"url":         ep.URL,
				"mime_type":   ep.MimeType,
				"pub_date":    ep.PubDate,
				"duration":    ep.Duration,
				"bytes_total": ep.BytesTotal,
				"updated_at":  now,
			}).Where(Eq{"id": old.ID})
			if _, err := r.executeSQL(ctx, upd); err != nil {
				return nil, err
			}
			continue
		}

		ep.ID = id.NewRandom()
		if ep.Status == "" {
			ep.Status = model.PodcastStatusNew
		}
		ep.CreatedAt = now
		ep.UpdatedAt = now
		if _, err := r.executeSQL(ctx, Insert(r.tableName).Model(ep)); err != nil {
			return nil, err
		}
	}

	var removed model.PodcastEpisodes
	for i := range existing {
		old := &existing[i]
		if _, keep := seen[old.GUID]; keep {
			continue
		}
		if err := r.deleteByID(ctx, old.ID); err != nil {
			return nil, err
		}
		removed = append(removed, *old)
	}
	return removed, nil
}

func (r *podcastEpisodeRepository) DeleteByChannel(ctx context.Context, channelID string) (model.PodcastEpisodes, error) {
	episodes, err := r.queryAll[model.PodcastEpisodes](ctx,
		r.newSelect(ctx).Columns("*").Where(Eq{"channel_id": channelID}))
	if err != nil {
		return nil, err
	}
	if err := r.delete(ctx, Eq{"channel_id": channelID}); err != nil {
		return nil, err
	}
	return episodes, nil
}

func (r *podcastEpisodeRepository) UpdateDownload(ctx context.Context, episodeID, status, localPath string, bytesDownloaded int64, errMsg string) error {
	values := map[SQL]any{
		"status":           status,
		"local_path":       localPath,
		"bytes_downloaded": bytesDownloaded,
		"error_message":    errMsg,
		"updated_at":       time.Now(),
	}
	if status == model.PodcastStatusCompleted {
		values["downloaded_at"] = time.Now()
	}
	_, err := r.executeSQL(ctx, Update(r.tableName).SetMap(values).Where(Eq{"id": episodeID}))
	return err
}

func (r *podcastEpisodeRepository) Delete(ctx context.Context, episodeID string) (*model.PodcastEpisode, error) {
	ep, err := r.Get(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	if err := r.deleteOwned(ctx, episodeID); err != nil {
		return nil, err
	}
	return ep, nil
}

var _ model.PodcastEpisodeRepository = (*podcastEpisodeRepository)(nil)
