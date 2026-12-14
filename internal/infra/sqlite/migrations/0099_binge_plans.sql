-- +goose Up
-- Binge plans (ADR 0033 §2, §4, §7, §10, §11; contract §4.8), phase 2a: the
-- plan, its members, anonymous holds and the snapshot backstop. Acquisition
-- (binge_targets, media_files.binge_plan_id) lands with phase 2b; nothing
-- here admits or deletes anything.
--
-- Times are unix ms; 0 means "never".

-- One row per plan. At most one OPEN plan per show (open = not ended or
-- declined, ADR 0033 §1). A plan Cinema starts for a show Curator does not
-- have yet has no media_item_id until approval adds the show, so the show is
-- also named by tmdb_id and uniqueness is enforced on whichever is known.
--
-- The policy columns are frozen at approval (§11): changing root, profile or
-- a larger budget needs the owner again, and admitting inside them does not.
CREATE TABLE binge_plans (
    id                    INTEGER PRIMARY KEY,
    media_item_id         INTEGER REFERENCES media_items(id) ON DELETE CASCADE,
    tmdb_id               INTEGER NOT NULL DEFAULT 0,
    state                 TEXT    NOT NULL CHECK (state IN
        ('pending_approval','active','caught_up','dormant','complete','ended','declined')),
    -- '' | space | floor | approval | pack_over_budget | group | invited
    waiting               TEXT    NOT NULL DEFAULT '',
    -- when waiting = group: the members (user_ids, comma-separated) the
    -- episode after the trail still waits for
    waiting_for           TEXT    NOT NULL DEFAULT '',
    -- The Cinema connection the plan belongs to (§1): issuer and the
    -- connection generation at creation. Events from another issuer are 403.
    issuer                TEXT    NOT NULL,
    connection_generation INTEGER NOT NULL DEFAULT 0,
    requester_user_id     TEXT    NOT NULL,
    requester_name        TEXT    NOT NULL DEFAULT '',
    invitations           INTEGER NOT NULL DEFAULT 0 CHECK (invitations >= 0),
    invitations_used      INTEGER NOT NULL DEFAULT 0 CHECK (invitations_used >= 0),
    root_folder_id        INTEGER NOT NULL DEFAULT 0,
    profile_id            INTEGER NOT NULL DEFAULT 0,
    lookahead             INTEGER NOT NULL DEFAULT 3 CHECK (lookahead >= 1),
    keep_after            INTEGER NOT NULL DEFAULT 1 CHECK (keep_after >= 0),
    wait_playback_secs    INTEGER NOT NULL DEFAULT 0,
    wait_mark_secs        INTEGER NOT NULL DEFAULT 3600,
    pause_days            INTEGER NOT NULL DEFAULT 21 CHECK (pause_days BETWEEN 7 AND 90),
    skip_days             INTEGER NOT NULL DEFAULT 7 CHECK (skip_days >= 0),
    budget_bytes          INTEGER NOT NULL DEFAULT 0 CHECK (budget_bytes >= 0),
    approved_by           TEXT    NOT NULL DEFAULT '',
    approved_at           INTEGER NOT NULL DEFAULT 0,
    -- when the plan last became dormant (§4); 0 while it is not
    dormant_since         INTEGER NOT NULL DEFAULT 0,
    -- when a member was first active (0 = never): an owner-started plan whose
    -- invited members have not accepted yet runs no dormancy clock (§2, §4)
    accepted_at           INTEGER NOT NULL DEFAULT 0,
    -- set after 30 days dormant: the owner is asked whether to end it
    dormant_prompt        INTEGER NOT NULL DEFAULT 0 CHECK (dormant_prompt IN (0,1)),
    -- approval added the show to the library (it was not there before)
    added_show            INTEGER NOT NULL DEFAULT 0 CHECK (added_show IN (0,1)),
    ended_at              INTEGER NOT NULL DEFAULT 0,
    -- owner | requester | admin | no_members | dormant | complete
    end_reason            TEXT    NOT NULL DEFAULT '',
    declined_reason       TEXT    NOT NULL DEFAULT '',
    created_at            INTEGER NOT NULL,
    updated_at            INTEGER NOT NULL,
    CHECK (media_item_id IS NOT NULL OR tmdb_id > 0)
) STRICT;
CREATE UNIQUE INDEX binge_plans_open_item ON binge_plans (media_item_id)
 WHERE media_item_id IS NOT NULL AND state NOT IN ('ended','declined');
CREATE UNIQUE INDEX binge_plans_open_tmdb ON binge_plans (tmdb_id)
 WHERE media_item_id IS NULL AND state NOT IN ('ended','declined');

-- Members are Cinema identities (§2), never inferred from watch history.
-- `pending` is a join awaiting the owner; `declined` is a join the owner
-- refused; `invited` is a person the owner named when starting the plan in
-- Curator, who counts for nothing until their own binge_join accepts. The pause clock (§4) runs only while an episode the member needs
-- is ready: clock_ms is what has accumulated since their last activity, and
-- clock_ticked_at is when the running clock last counted (0 = stopped). A
-- tick counts at most a couple of reconcile intervals, so Curator's own
-- downtime never counts toward a pause.
CREATE TABLE binge_members (
    id               INTEGER PRIMARY KEY,
    plan_id          INTEGER NOT NULL REFERENCES binge_plans(id) ON DELETE CASCADE,
    issuer           TEXT    NOT NULL,
    user_id          TEXT    NOT NULL,
    display_name     TEXT    NOT NULL DEFAULT '',
    from_season      INTEGER NOT NULL DEFAULT 1 CHECK (from_season >= 1),
    from_episode     INTEGER NOT NULL DEFAULT 1 CHECK (from_episode >= 1),
    state            TEXT    NOT NULL CHECK (state IN ('invited','pending','active','paused','left','declined')),
    -- requester | invitation | approved (by the owner) | request (a pending join)
    joined_by        TEXT    NOT NULL CHECK (joined_by IN ('requester','invitation','approved','request')),
    invitation       TEXT    NOT NULL DEFAULT '',
    last_activity_at INTEGER NOT NULL DEFAULT 0,
    clock_ms         INTEGER NOT NULL DEFAULT 0,
    clock_ticked_at  INTEGER NOT NULL DEFAULT 0,
    joined_at        INTEGER NOT NULL,
    paused_at        INTEGER NOT NULL DEFAULT 0,
    left_at          INTEGER NOT NULL DEFAULT 0,
    updated_at       INTEGER NOT NULL,
    UNIQUE (plan_id, issuer, user_id)
) STRICT;
CREATE UNIQUE INDEX binge_members_invitation ON binge_members (plan_id, invitation)
 WHERE invitation <> '';

-- Non-member playback on a plan's show (§5, §10). holder_ref is Cinema's
-- HMAC of the plan and the user: Curator counts and releases holds exactly
-- and never learns who holds them.
CREATE TABLE binge_holds (
    plan_id    INTEGER NOT NULL REFERENCES binge_plans(id) ON DELETE CASCADE,
    holder_ref TEXT    NOT NULL,
    season     INTEGER NOT NULL,
    episode    INTEGER NOT NULL,
    finished   INTEGER NOT NULL DEFAULT 0 CHECK (finished IN (0,1)),
    last_at    INTEGER NOT NULL,
    PRIMARY KEY (plan_id, holder_ref, season, episode)
) STRICT;

-- The latest binge_sync entry per current member (§10); offloads read each
-- required member's received_at for freshness. An entry whose seq is older
-- than the last event applied for that person and show is ignored, so a
-- snapshot built before an `unwatched` cannot undo it. Episode lists are
-- JSON arrays of [season, episode].
CREATE TABLE binge_sync (
    plan_id      INTEGER NOT NULL REFERENCES binge_plans(id) ON DELETE CASCADE,
    user_id      TEXT    NOT NULL,
    seq          INTEGER NOT NULL,
    from_season  INTEGER NOT NULL DEFAULT 1,
    from_episode INTEGER NOT NULL DEFAULT 1,
    watched      TEXT    NOT NULL DEFAULT '[]',
    skipped      TEXT    NOT NULL DEFAULT '[]',
    in_progress  TEXT    NOT NULL DEFAULT '[]',
    snapshot_at  INTEGER NOT NULL,
    received_at  INTEGER NOT NULL,
    PRIMARY KEY (plan_id, user_id)
) STRICT;

-- +goose Down
DROP TABLE binge_sync;
DROP TABLE binge_holds;
DROP TABLE binge_members;
DROP TABLE binge_plans;
