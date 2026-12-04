-- +goose Up
-- +goose StatementBegin
create table podcast_channel
(
    id                varchar(255) not null primary key,
    user_id           varchar(255) not null references user (id) on delete cascade,
    feed_url          varchar      not null,
    title             varchar      not null default '',
    description       text         not null default '',
    link              varchar      not null default '',
    image_url         varchar      not null default '',
    status            varchar      not null default 'new',
    error_message     varchar      not null default '',
    last_refreshed_at datetime,
    created_at        datetime     not null,
    updated_at        datetime     not null
);

create index podcast_channel_user_id on podcast_channel (user_id);
create unique index podcast_channel_user_feed on podcast_channel (user_id, feed_url);

create table podcast_episode
(
    id               varchar(255) not null primary key,
    channel_id       varchar(255) not null references podcast_channel (id) on delete cascade,
    user_id          varchar(255) not null references user (id) on delete cascade,
    guid             varchar      not null,
    title            varchar      not null default '',
    description      text         not null default '',
    link             varchar      not null default '',
    url              varchar      not null default '',
    mime_type        varchar      not null default '',
    pub_date         datetime,
    duration         integer      not null default 0,
    bytes_total      integer      not null default 0,
    status           varchar      not null default 'new',
    error_message    varchar      not null default '',
    local_path       varchar      not null default '',
    bytes_downloaded integer      not null default 0,
    downloaded_at    datetime,
    created_at       datetime     not null,
    updated_at       datetime     not null,
    unique (channel_id, guid)
);

create index podcast_episode_channel on podcast_episode (channel_id);
create index podcast_episode_user_pubdate on podcast_episode (user_id, pub_date desc);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
drop table if exists podcast_episode;
drop table if exists podcast_channel;
-- +goose StatementEnd
