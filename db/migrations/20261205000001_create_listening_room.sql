-- +goose Up
-- +goose StatementBegin
create table listening_room (
    id               varchar(255) not null primary key,
    user_id          varchar(255) not null
        references user(id) on update cascade on delete cascade,
    description      varchar not null default '',
    expires_at       datetime not null,
    revoked          bool not null default false,
    queue_version    integer not null default 0,
    state_version    integer not null default 0,
    items            varchar not null default '',
    current          integer not null default 0,
    position         integer not null default 0,
    updated_at       datetime not null,
    created_at       datetime not null
);
create index listening_room_user_id on listening_room(user_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
drop table listening_room;
-- +goose StatementEnd
