package persistence

import (
	"context"
	"time"

	. "github.com/navidrome/navidrome/db/sqlb"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/model/id"
)

type podcastChannelRepository struct {
	sqlRepository
	ownership
}

func newPodcastChannelRepository(db DBTX) model.PodcastChannelRepository {
	r := newRepository[model.PodcastChannel](db, "podcast_channel", tableConfig{
		sorts: map[string]SQL{
			"title":      "title",
			"created_at": "created_at",
			"updated_at": "updated_at",
		},
	})
	return &podcastChannelRepository{sqlRepository: r, ownership: ownership{sqlRepository: r}}
}

func (r *podcastChannelRepository) CountAll(ctx context.Context, options ...model.QueryOptions) (int64, error) {
	sel := r.newSelect(ctx, options...).Where(r.addRestriction(ctx))
	return r.count(ctx, sel, options...)
}

func (r *podcastChannelRepository) Get(ctx context.Context, id string) (*model.PodcastChannel, error) {
	sel := r.newSelect(ctx).Columns("*").Where(r.addRestriction(ctx, Eq{"id": id}))
	res, err := r.queryOne[model.PodcastChannel](ctx, sel)
	if err != nil {
		return &res, err
	}
	return &res, nil
}

func (r *podcastChannelRepository) GetAll(ctx context.Context, options ...model.QueryOptions) (model.PodcastChannels, error) {
	sel := r.newSelect(ctx, options...).Columns("*").Where(r.addRestriction(ctx))
	return r.queryAll[model.PodcastChannels](ctx, sel)
}

func (r *podcastChannelRepository) GetByFeedURL(ctx context.Context, feedURL string) (*model.PodcastChannel, error) {
	sel := r.newSelect(ctx).Columns("*").Where(r.addRestriction(ctx, Eq{"feed_url": feedURL}))
	res, err := r.queryOne[model.PodcastChannel](ctx, sel)
	if err != nil {
		return &res, err
	}
	return &res, nil
}

func (r *podcastChannelRepository) Put(ctx context.Context, channel *model.PodcastChannel, colsToUpdate ...string) error {
	now := time.Now()
	channel.UpdatedAt = now
	if channel.ID == "" {
		channel.CreatedAt = now
		channel.ID = id.NewRandom()
	}
	if len(colsToUpdate) > 0 {
		colsToUpdate = append(colsToUpdate, "UpdatedAt")
	}
	_, err := r.put(ctx, channel.ID, channel, colsToUpdate...)
	return err
}

func (r *podcastChannelRepository) UpdateSync(ctx context.Context, id string, fields model.PodcastSyncFields) error {
	values := map[SQL]any{
		"title":             fields.Title,
		"description":       fields.Description,
		"link":              fields.Link,
		"image_url":         fields.ImageURL,
		"status":            fields.Status,
		"error_message":     fields.ErrorMessage,
		"last_refreshed_at": fields.LastRefreshedAt,
		"updated_at":        time.Now(),
	}
	return r.updateOwnedRow(ctx, id, ownerOrAdmin, values)
}

func (r *podcastChannelRepository) Delete(ctx context.Context, id string) error {
	return r.deleteOwned(ctx, id)
}

var _ model.PodcastChannelRepository = (*podcastChannelRepository)(nil)
