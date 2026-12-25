# ADR 0033 — Binge plans: acquire ahead of a named group, offload behind it

**Status:** accepted (phase 1 built in 0.60.2; plans core in 0.61.0; acquisition built in 0.63.0; offload built in 0.64.0; screens built in 0.65.0; Runner priority built in 0.66.0; binge as the show's toggle, amended 2026-12-19) · **Date:** 2026-12-13 ·
**Contract:** [binge](../PIPELINE_CONTRACT.md#48-binge--watch-signals-and-binge_status-proposed) (section 4.8)

**Amends:** [ADR 0028](0028-offload.md) (a second automatic starter of
offloads) · [ADR 0030](0030-household-accounts-and-requests.md) (a standing
approval beside the frozen request) ·
[ADR 0032](0032-storage-io-and-after-watching.md) §4 (whose watching counts).

**Read with:** [ADR 0024](0024-season-acquisition.md) (season packs) ·
[ADR 0026](0026-pipeline-contract-v2.md) (outbox) ·
[ADR 0027](0027-rematch-file-moves.md) (Re-match) · the UI proposal (eight
frames: Cinema start, show page, Up next, Home rail, join and end; Curator
approval, series panel, list).

## Context

A household wants to watch a show it does not have, together, starting now.
Today that means adding the whole series, which downloads every season onto a
disk that is already full, then remembering to offload what everyone has
seen. Curator has the parts but not the policy that ties them together:

- acquisition and import;
- offload that keeps the title and its watch history (ADR 0028);
- an engine that offloads behind watching (ADR 0032 §4);
- watch events from Cinema.

What is missing is a small window that moves with the people actually
watching:

- **ahead:** a few episodes ready before anyone gets there;
- **behind:** episodes gone once *the group* has seen them, keeping the last
  one in case someone wants to go back.

"The group" is the hard part. ADR 0032's `everyone` means every username ever
seen watching the show. One person sampling an episode then blocks offloads
for good, and a renamed account looks like a new person. Answering "who has to
have watched it" needs three things:

- an explicit list of people;
- signals that say who is *watching*, not only who finished, and that are
  never silently lost;
- an answer for people who stop.

## Decision

### 1. Ownership: Curator owns the plan, Cinema owns the people, Runner is unchanged

- **Curator** owns a per-show **binge plan**: members, window, budget, state,
  what it acquired, and every acquisition and offload decision.
- **Cinema** owns starting, inviting, joining and leaving (its users are the
  members), and it is the only source of watch signals. It reads the plan's
  state; it never decides.
- **Runner** gets nothing new. Curator gains a client call for Runner's
  existing `PUT /api/v1/jobs/{id}/priority` (§9).

A plan belongs to one Cinema connection. The connection is fixed by the API
key the request came with: a plan event (§4.8's `binge_*`, `holder`,
`binge_sync`, `binge_status`) whose `issuer` does not match the key's
connection is refused with `403`. *Amended during build:* a watch event
whose identity cannot be verified is not refused; it is kept by username,
like a watch from an old Cinema, and counts for after-watching but never for
a plan (members never match by name). One show has at most one open plan, where
open means not `ended` or `declined`.

### 2. Members are explicit Cinema identities, each with a starting point

- **Identity.** A member is `(issuer, user_id)`: the Cinema issuer UUID and
  the user's permanent wire UUID (ADR 0030's identifiers). The username is
  kept for display only and never matches anything.
- **Starting point.** Each member has a `from` episode, which defaults to S1
  E1. Episodes before it never wait for that member, so someone who has
  already seen season 1 starts at S2 E1.
- **Membership is never inferred from watch history.** People become members
  in three ways:
  - **Requesting:** the requester of an approved plan.
  - **Accepting an invitation.** An approval allows up to the number of
    invitations the request carried. Cinema keeps invitations to itself, and
    Curator learns who an invitee is only when they accept, so no one is named
    to Curator before they consent.
  - **An approved join.** A join from anyone else needs the owner's OK,
    because their backfill can bring offloaded episodes back.
- **Member states:** `active`, `paused` (§4) and `left`. Cinema sends
  `binge_leave` when a user leaves, and when a Cinema user is deleted.
- **Ending.** A plan ends when no active or paused member remains. It is
  `dormant` while members remain but none is active.
- *Amended 2026-12-19: binge is the show's toggle; the owner opens a plan
  and names no one.* This replaces the owner-started invitations built in
  0.65.0. Those named Cinema people from watch history, and Cinema sends a
  non-member's named watches only when its server-wide setting is on, so the
  list was usually empty and no plan could start. Naming people was also
  weaker consent than letting them join.
  - **Opening.** The owner turns binge on for a show: in Add media, with
    Binge as the series' monitoring, or with the toggle on the show's page.
    That approves a plan with no requester and no members (`open_join`).
    From the show's page the settings and defaults are shown first (§11);
    Add media opens it under the defaults, which the show's page changes.
  - **A fourth way in.** Any user of the plan's Cinema connection who sends
    `binge_join` for an opened plan is an active member at once. The owner's
    act of opening it is the standing approval of joins, and of their
    backfill (§6, §11). The budget and pause days bound what that costs.
  - **Waiting.** With no active or paused member the plan is `dormant` with
    waiting `join` and no dormancy clock, however long it waits.
  - **Ending.** An opened plan is never ended for having no members or for
    dormancy. The owner ends it, by switching the show out of the `binge`
    mode or from its page, or completion does (§7).
  - **Discovery.** `binge_status` without show ids lists the opened plans
    the asker is not in under a separate `open_plans` key, so Cinema can
    offer them without mistaking them for the asker's own.
  - **Removing a member** (amended 2026-12-20; this closes the gap the
    first amendment left). The owner can remove an active or paused member
    of any open plan, at once. It reads as an owner's no (`declined`), as a
    declined join does: what only they still needed is offloaded like after
    a leave, `binge_leave` changes nothing more, and their next `binge_join`
    is a join request the owner decides, invitation or not, even on an
    opened plan; asking again changes nothing until the owner decides.
    `open_plans` stops offering them that plan. The owner approving a later
    join lets them back in, as an approved member: a removed requester does
    not get the requester's rights back. Removing the last member of a plan
    Cinema asked for ends it as the owner's act (`owner`); an opened plan
    waits for a join instead.
  - **Migration.** Plans that had invitees become opened plans, and the
    invitees are removed; none of them had consented.
- **No Curator account is needed:** a member is a Cinema person. A Curator
  account linked to that identity (ADR 0030) sees the plan in its requests
  view, and linking grants nothing more.

### 3. Positions, lead, trail and the window

Plans cover seasons above 0 only, in air order. Specials are never part of a
plan.

- **A member's watch** of an episode is their latest `watched` not followed by
  `unwatched`. Within a plan it holds regardless of file age.
  - ADR 0032's rule that a re-acquired episode must be watched again does not
    apply to plan files. Otherwise backfilling one member would undo
    everyone else's progress.
- **Position.** A member's **next** episode is the first one they have not
  watched after their most recently *watched* episode, or their `from` if they
  have watched nothing yet. `started` does not move it, so sampling the finale
  does not move anything.
- **Skipped episodes.** An episode a member has not watched, behind their
  latest watch, stops waiting for that member after `skip_days` (default 7),
  or at once if Cinema sends `skipped` for it. Without this, one skipped
  episode would hold the trail, and so the budget, for good.
  - *Decided during build:* `skip_days` applies only to an episode behind
    their most recent watch and never to their next episode or later. It
    counts from their earliest watch of a later episode, the first sign they
    had moved past it. A member who sampled E6 early and then went back to E2
    still holds E3 to E5. A member who missed E4 on the way to E15 stops
    holding it `skip_days` after watching E5, not after E15.
- **Lead:** the furthest *next* of any active member.
- **Trail:** the last episode of the unbroken run, from the earliest active
  member's `from`, that every active member required for it has watched. A
  member is required for an episode when it is at or after their `from` and
  they have not skipped it.
- **The window** is the union, over active members, of their next episode
  through `next + lookahead - 1` (default `lookahead` 3). It covers
  **backfill** for a member who is behind, including one returning from a
  pause.
- **Admission order** follows the window:
  - first, each member's next episode, the lead's first;
  - then the rest of the lead's window;
  - then the rest of the other members' windows.
- **When the members spread too far apart.** What fills the budget then is the
  span kept on disk from the trail to the lead, not the window. When that span
  is what puts the plan at its budget, the plan says `waiting: group`, naming
  the members the episode after the trail still waits for, rather than
  `waiting: space`. The lead stalls until they catch up, pause or leave. This is intended: the group
  watches together within the budget it was given.
- **Caught up.** The window is cut at the last aired episode. When that cut is
  what limits it, the plan is `caught_up` and admits each new episode as it
  airs.
- **When the lead falls back.** If a member leaves or is paused, the window can
  shrink. Grabs already in flight past it are kept and count toward the
  budget; they are not cancelled.

### 4. Pausing: people who stop watching stop holding the trail

- **The pause clock.** It runs for a member only while an episode they need is
  `ready` on disk. A break in airing, or a slow download, never pauses anyone.
- **Pausing.** After **21 days** on that clock with no `started`, `watched` or
  `unwatched` from the member, they are `paused`, which drops them from the
  trail and the window. The owner can set the days per plan, from 7 to 90.
- **Coming back.** A paused member who plays the show, or presses *Pick up at
  E4* (`binge_join`, optionally with a new `from`), is active again without
  the owner's OK. Their backfill is re-acquired within the budget (§6).
- **Warnings.** Cinema warns a member before they are paused ("you'll stop
  holding episodes in 3 days") and tells them when it happens. The owner sees
  it on the plan.
- **Dormant plans.** A plan with no active member is `dormant`. After 30 days
  dormant, the owner is prompted. After 90 days it ends (§7), and its files
  stay as ordinary library files.

### 5. Offloading behind the trail

Plan offloads use ADR 0032's evaluation and `StartOffload` path, with a member
set in place of `anyone | everyone | chosen` (amending §4 there). An episode
is offloaded only when **all** of these hold:

- **The plan acquired it.** The file carries this plan's id (§8). A file that
  was already in the library, came from any other grab, or was replaced by an
  upgrade or an owner's Re-acquire is never offloaded by a plan.
- **Everyone required has watched it.** It is at least `keep_after` episodes
  before the trail (default `keep_after` 1, which keeps the trail episode
  itself), and every active member required for it has watched it.
- **The wait has passed.** It has been at least the wait since the last of
  those watches. There are two waits:
  - **After playback** (`watched` with `source: playback`): 0 by default.
    `keep_after` is the safety margin, and a longer wait would hold a whole
    evening's binge on disk and stall the budget.
  - **After mark-watched** (`source: mark`): 1 hour by default, so that
    marking a season watched by mistake can be undone before anything is
    deleted.
- **No one holds it:**
  - **A member's watch-through in progress** holds it. That is a `started`
    newer than their last `watched`, for example a rewatch.
  - **A non-member's playback** holds it until they finish, or until 21 days
    after their last progress. Holders are counted separately by an opaque
    `holder_ref` (§10), and Curator never learns their name.
- **Curator's watch state for the plan is fresh, and it agrees.** Curator has
  a `binge_sync` snapshot (§10) under 1 hour old. Both that snapshot and the
  applied event state say every required member watched the episode. If
  either is missing, or they disagree, nothing is offloaded.

*Amended 2026-12-24 (0.67.4), after a review of the finished build:*

- **Leaving part-way through an episode does not release it.** Leaving still
  takes effect at once for everything else. The episode they had started and
  not finished stays held for 1 hour, by which time Cinema's `holder` for them
  has arrived and takes over. Someone the owner **removed** stays named in
  Cinema, which is told nothing of a removal, so no `holder` comes: their own
  `started` holds the episode until their `watched`, or for 21 days. If they
  leave in Cinema too, that hold gets the same 1 hour from then on.
- **The snapshot must back a skip too.** For an episode a member no longer
  waits for, their snapshot must list it skipped or watched, or, for a skip by
  time (§3), list a watch of a later episode. Otherwise it is kept.
- **A rewatch in the snapshot holds the episode** (listed both watched and
  `in_progress`), for paused members as well: its `started` can still be on its
  way when the snapshot comes. A complete plan does not stay open for it.
  `in_progress` alone does not hold: Cinema keeps it, with no age, for
  anything someone once began.
- **Undoing a skip is an `unwatched`** with `skip_undone` (§10), and the episode
  waits for that person again. The days of a skip by time (§3) start over from
  an undo or a mark-unwatched.
- **A skip ends with its membership,** as in Cinema: one made before the person
  last joined does not count.

**How it runs.** Each offload is an ordinary episode-scope `StartOffload`,
with the preview fingerprint, history, fences and Cinema sub-deliveries of
ADR 0028. A multi-episode file goes only when every episode on it qualifies.

*Decided during build (0.64.0):*

- "The plan acquired it" means every file of the episode on disk, every
  copy included, carries the plan's id. An episode-scope Offload deletes all
  of them, so an owner's copy beside the plan's file keeps the episode.
- An episode the watch rules let go but no fresh, agreeing snapshot backs is
  `kept` with reason `sync` in `binge_status`: nothing is deleted while
  Cinema is unreachable, and Cinema can say why.
- Before an offload starts, its episodes' targets are marked acquired, so
  admission later re-acquires them for a member's backfill as plan-offloaded
  (§11), even if the reconcile pass never recorded it.
- Each offload's request id carries the plan and the file ids, under the
  prefix `binge:`, which a person's Offload may not use. A group whose
  Offload finished, or that a person stopped, is never started again; new
  files, after a re-acquire, are a new request. A failed one, or one waiting
  for review, is retried under a new request (`:r<n>`) after a backoff of 15
  minutes doubling to 6 hours.
- A plan's Offload may wait queued. Right before it deletes anything the
  plan is asked again, under its lock, whether that exact group still goes
  now; if not (a hold, a rewatch, an unwatched, a stale snapshot, a plan no
  longer offloading) it is cancelled with nothing deleted, and starts again
  under a new request once the group goes again. A restart's resume asks
  the same way. Each pass, and each hold, also cancels the plan's queued
  offloads whose group no longer goes.
- An Offload a person's request also joined (same title and files) is never
  cancelled by the plan, and counts as open until it finishes.
- The show's after-watching rule treats a file carrying a plan id as not
  there. A season holding one is neither counted nor offloaded as a season,
  since a season Offload deletes every file of the season.

**Offloads never go faster to make room.** The budget and the disk floor
pause acquisition (§6), not the other way round. A `dormant` plan offloads
nothing, because an empty member set must not read as "everyone has watched".

**The show's own rule.** While a plan is open, the show's after-watching rule
skips the plan's files. When the plan ends, they become ordinary library files
and that rule applies again.

### 6. Budget and space

- **Usage.** Each plan has a byte **budget**. Its usage is the bytes of the
  plan's files on disk plus the expected size of plan grabs in flight.
- **At the budget,** nothing more is admitted, and the plan says `waiting:
  space`.
  - *Amended, decided during build:* the next aired episode of each member
    the trail is waiting for (those the episode after the trail still
    waits for, the `waiting_for` set) is still admitted at the budget
    (never at the store's floor). Otherwise a budget filled by the
    trail-to-lead span would deadlock: the member behind could never get
    the episode that moves the trail. No other member's next episode is
    exempt, so the lead stalls at the budget (§3) rather than creeping past
    it one episode at a time. The rest of the window waits for space.
    These episodes are admitted in a pass of their own before the window,
    so a lookahead that filled the budget earlier in admission order never
    hides them.
  - *Decided during build:* each admitted episode carries a release cap:
    the budget's room, or twice the episode's expected size when that is
    larger (so an episode admitted over the budget is still grabbed at a
    normal size). Every automatic grab for the plan honours it, and the
    store's floor is checked again when a grab is made, not only when an
    episode is admitted.
- **At the store's floor** (ADR 0032 §2), every plan on that store stops
  admitting new grabs. Imports already admitted are parked by ADR 0032 §3 as
  any import is.
- **Default budget.** The approval shows an estimate: the profile's median
  episode size for the show × (`lookahead` + `keep_after` + 2). The extra
  episode covers a release in flight. The default budget is the estimate
  rounded up.
- **Owner-offloaded episodes.** For a show already in the library, the
  approval lists any episodes the owner offloaded that fall inside a member's
  window. Approving re-acquires them, as ADR 0030 requires.
  - *Amended 2026-12-19:* opening a plan (§2) lists every regular episode
    the owner offloaded from the show, and approves re-acquiring any of
    them that a joiner's window reaches. Episodes offloaded after opening
    are not on that list.
- **Cinema** shows the budget only as `waiting: space`, never in bytes.

### 7. States

| State | Means |
|---|---|
| `pending_approval` | Asked from Cinema, or drafted by the owner; nothing admitted. |
| `active` | Window being kept. |
| `caught_up` | Window cut at the last aired episode; each new episode is admitted when it airs. |
| `dormant` | Members remain, none active; nothing admitted, nothing offloaded. |
| `complete` | The show has ended and every active member has watched the last episode; offloads finish, nothing more is admitted. |
| `ended` | Ended by the owner, the requester or a Cinema admin; no member left; or 90 days dormant. |
| `declined` | The owner said no, with a reason Cinema shows the person who asked, for 7 days. |

- **Ending** cancels plan grabs not yet imported and stops offloads not yet
  started. An offload already running finishes, as ADR 0028 §6 requires.
- **What is on disk stays,** as ordinary library files: the plan id is
  cleared from them.
- **`complete`** becomes `ended` on its own once its last offload has settled.
  - *Decided during build (0.64.0):* settled means no offload the plan
    started is still open, every plan file that could go now has its
    Offload, and no plan file is waiting on something bounded that will let
    it go: the mark-watched wait, a skip not yet due, a non-member's hold
    (at most 21 days) or a snapshot. A file kept for `keep_after` or for a
    member's rewatch in progress does not hold the plan open; when it ends,
    such files fall to the show's own rule. A `complete` plan whose Cinema
    stops sending snapshots stays `complete` until they resume or the plan
    is ended. A failed plan offload, or one waiting for review, is retried,
    so it does not settle; only a finished one, or one a person stopped,
    does.
  - When an Offload would make Cinema drop the title's watch history (a
    Cinema without the offload feature), plans offload nothing and their
    episodes are `kept` with reason `offload_unavailable`. An `active` or
    `caught_up` plan keeps waiting, as with missing snapshots. A `complete`
    plan asks Cinema again at that moment, as an Offload does before a
    moved request (ADR 0028 §7); only a read that succeeds and confirms the
    feature missing settles it. It then ends with `end_reason`
    `offload_unavailable`, shown in the owner's plan view, and its files
    fall to the show's own rule. A failed or unknown read keeps it
    waiting: a transient error never ends a plan. Only the minute pass
    reads, never a request from Cinema, and a failed or unknown read is not
    repeated for that plan for 10 minutes. A notifier that cannot probe its
    features gives an unknown read, so it never ends a plan with
    `offload_unavailable`.
  - Ending cancels the plan's offloads not yet started and those waiting
    for review, unless a person also asked for them; one already deleting
    finishes.

### 8. Acquisition: a standing intent with its own targets

A plan is a durable intent in the style of an approved household request
(ADR 0030):

- stable admission identity;
- per-target due order and backoff that survive restart;
- a frozen origin;
- the existing search, download and import services.

The household tables cannot hold it as built:

- their targets are bound to an approval generation and a scope fingerprint;
- their series grabs refuse packs;
- a failed grab goes to `needs_review`.

So a plan adds:

- **Its own targets.** `binge_targets` holds one row per admitted episode,
  added and retired as the window moves, under the plan's frozen policy.
- **Automatic retry.** A failed grab blocklists the release and retries the
  target with the next candidate, with backoff. A plan target never waits for
  review.
  - *Decided during build:* when the library refuses the import at the
    destination (another release would meet the same verdict), the target
    is not regrabbed every backoff: it says `library_blocked` and is
    searched again daily.
- **A per-file plan id.** `media_files.binge_plan_id` is set at import from
  the grab's origin. Re-match (ADR 0027) keeps it. It is cleared when the file
  is replaced by an upgrade or an owner's Re-acquire, and when the plan ends.
  §5 offloads only files carrying it.
- **Episode releases first.** A season pack is admitted only when:
  - no episode release was found for a target after its first search pass;
    and
  - the pack fits the remaining budget.

  Its extra episodes carry the plan id and follow the trail like any other;
  they are never offloaded unwatched.
  - *Decided during build:* a plan grab imports only episodes that have a
    live target of the plan and no file on disk. A pack never replaces a
    file the library holds, never brings back an owner-offloaded episode
    the plan did not admit, and only the files it adds for its targets
    carry the plan id. A pack that never fits shows
  `waiting: pack_over_budget`. ADR 0024's pack-first rule does not apply.
- **A new monitor mode, `binge`.** A show added by a plan, or switched to it,
  wants exactly the episodes its plan admits.
  - Ordinary wanted passes, RSS, upgrades and new seasons read nothing else
    for it.
  - The compat API reports its episodes as unmonitored unless admitted.
  - It is one more term in the single `Mon` computation, beside
    `offloaded_at` (ADR 0028 §1).
  - A show already in the library under another mode keeps that mode. Its
    plan admits only the episodes in the window that are missing.
  - When a plan ends, the show stays in `binge` and wants nothing more, until
    the owner picks another mode.
  - *Amended 2026-12-19:* the mode is also the owner's toggle. Opening a
    plan for a show Curator has switches it to `binge`; switching a show
    out of `binge` ends the plan the owner opened. Plans Cinema asked for
    never depended on the show's mode and are not ended by a mode change.

### 9. Runner priority: reconciled, never forced

Each time a member's next episode changes, and once a minute, Curator
reconciles the priority of the plan jobs it has in Runner:

- **100** for each active member's next episode;
- **50** for the rest of the window and for backfill.

**Never 900.** Runner's force priority ignores the queue pause and the quota,
and a person's pause must win.

**Rules for the call:**

- Curator records the priority it last set on each job. It changes a job only
  if Runner still reports that value, so a priority set by hand is never
  overwritten.
  - *Amended 2026-12-24 (0.67.4):* Curator also records the priority it is
    about to set, before it asks Runner. If the record of a change was lost,
    that is how the next pass knows the new value for its own. Before this,
    any value equal to the one it wanted next was taken for its own, so a
    priority set by hand to 100 or 50 could be overwritten later.
- A failure is logged and retried on the next pass, and it never blocks
  acquisition.

**Decided during build:**

- A plan never raises a job above 100. When the window moves past a grab, or
  the plan ends, the grab returns to the show's own priority, the one an
  ordinary grab of the show gets, even if that is 900.
- Runner has no compare-and-set. Curator reads a job's priority and then
  writes the new one, so a change a person makes between the read and the
  write is overwritten. That window is one request long.
- The calls run on a worker of their own, never under a plan's lock, with a
  5-second limit per request. A Runner that stops answering is asked once per
  pass, so it can't stall a plan's events or the minute pass.
- Runner answers 404 both for a job that is gone and for a change it refused.
  Curator reads the job again to tell them apart, and it records a new
  priority only after Runner accepts it.

This needs a new set-priority call in the nzbd adapter. Runner itself is
unchanged.

### 10. The wire (contract §4.8)

**Delivery Cinema guarantees.** For plan-show events, Cinema's watched outbox
changes in four ways. Today it gives up after 4 attempts or on any 4xx,
reorders retries and enqueues best-effort.

- **Same transaction.** The event is enqueued in the same transaction as the
  progress or watched write that caused it.
- **Never terminal on transport errors or 5xx.** It retries with capped
  backoff for as long as it takes. A 4xx still fails for good, and the failure
  is shown on the Curator card.
- **In order.** Delivery is head-of-line per `(user_id, show)`.
- **Sequenced.** Each event carries `at` and a `seq` that only increases per
  `(user_id, show)`, the same key as the head-of-line ordering. Curator drops
  an event whose `seq` is not newer than the last it applied for that user and
  show.

**Cinema → Curator events:**

- `issuer`, `user_id`, `at` and `seq` on every event. `user` stays, as the
  display name.
- **`started`**, once per user, episode and watch-through, when playback first
  passes 2 minutes or 5% of the runtime, whichever is earlier.
- **`unwatched`**, on mark-unwatched, and when a member undoes *Skip this
  episode* (amended 2026-12-24; that one carries `skip_undone: true`, and
  only it takes the skip back).
- **`skipped`**, when a member chooses *Skip this episode* in Cinema.
- **`source`** on `watched`: `playback` or `mark` (§5's two waits).
- **`holder`**, for non-members on a show with an open plan. It carries no
  user, only `holder_ref` and `finished`. `holder_ref` is an HMAC, under a
  Cinema-held key, of the plan and the user. Counts and releases are exact,
  and the identity stays out of Curator.
  - In a small household an anonymous hold is still guessable. The join
    dialog says so.
- **`binge_start`**, `binge_join`, `binge_leave` and `binge_end` carry the act
  and the person doing it.
  - `binge_start` carries `from` and an invitation count, never the
    invitees' identities.
  - `binge_join` carries `from` and, when accepting, the invitation id.
- **`binge_sync`**, every 15 minutes per open plan: each member's watched set,
  their skipped episodes, their watch-through in progress and their `from`.
  - Each member's entry carries that user's `seq` for the show at snapshot
    time. Curator ignores an entry older than the last `seq` it applied, so a
    snapshot built before an `unwatched` cannot undo it.
  - It is the backstop that makes a lost event harmless. §5 offloads only
    where it and the event state agree.

**Consent and the server-wide setting.** Today Cinema sends watch events only
when `Send watch state to Curator` is on, because they name people. Joining a
plan is that consent for one person and one show. So members' named events
for that show are sent whatever the setting. Everyone else, on a show with a
plan, is sent only as `holder`, plus named events if the setting is on, as
today.

**Curator → Cinema: `binge_status`**, a direct read (not on the outbox) on the
same webhook.

- **With a show's ids,** it returns:
  - the plan's state and waiting reason;
  - the lead and trail;
  - each episode's state: `offloaded`, `kept` (with a reason), `ready`,
    `downloading` (with progress), `searching`, `waiting_space` or
    `not_aired` (with the air date);
  - **members and their positions, only when the asker is a member,** the
    requester or a Cinema admin.
- **Without ids,** it returns the asker's plans for Home, plus `plan_shows`.
  Cinema needs `plan_shows` to apply the consent rule and to send `holder`.
- **Polling.** Cinema polls it while a show page, Up next or Home is on
  screen. It never blocks playback on it.
- **Plan events are asynchronous.** Cinema learns their result only through
  this read.
- **Old Curators.** A Curator without binge support answers an unknown event
  with `200 {"matched": false}`. A reply without `state` therefore means no
  binge support.

### 11. Approval: one standing approval per plan (amends ADR 0030)

- **What one approval freezes.** The owner approves a plan once, in the
  requests view. The approval freezes:
  - the show identity;
  - the requester and the invitation count;
  - the Cinema connection;
  - the root folder;
  - the profile;
  - `lookahead`, `keep_after`, `wait` and the pause days;
  - the budget.
- **The carve-out.** Admitting a target inside the frozen policy needs no
  further review. ADR 0030 freezes a request's scope; a plan's scope moves
  with the window, bounded by the budget, which a frozen episode list cannot
  express.
- **What needs the owner again:**
  - a join that is not an accepted invitation, unless the owner opened the
    plan (§2);
  - a larger budget;
  - another root or profile.

  ADR 0030's rule that changed identity or policy needs another review
  stands.
- **Re-acquiring plan-offloaded episodes** for an approved member's backfill
  is approved by the plan itself. That is ADR 0030's "explicitly included".
  Owner-offloaded episodes are re-acquired only if listed in the approval
  (§6).
- **A plan the owner starts** in Curator, or from Cinema while signed in as a
  Cinema user linked to an active Curator owner account, is approved by that
  act. The settings and defaults are still shown first.
  - *Amended 2026-12-19:* starting in Curator is opening the plan (§2): it
    freezes no requester and no invitation count. Add media opens it under
    the defaults; the show's page shows them first.

## Phases

Each phase lands and is useful on its own.

1. **Signals.**
   - Cinema: `issuer`, `user_id`, `at` and `seq` on every event, plus
     `started` and `unwatched`, with the outbox's same-transaction enqueue and
     ordering.
   - Curator:
     - binds `issuer` to the connection key;
     - re-keys `plurx_watched` on `(media_item_id, issuer, user_id, season,
       episode)`, with separate `started_at`, `watched_at` and `unwatched_at`
       (today's `ON CONFLICT REPLACE` row would let a rewatch erase a watch);
     - keys ADR 0032's `everyone` by `user_id`.
   - Legacy username-only rows keep counting under `everyone`, by username,
     and never count for a plan.
   - What it fixes on its own: renames, and a rewatch erasing a watch, for
     after-watching. The never-terminal retry covers plan shows only, from
     phase 2.
2. **Plans in Curator, ahead and behind.**
   - Curator: the plan, the approval, `binge_targets`, the per-file plan id,
     the `binge` mode, the window, the trail, pausing and dormancy.
   - Cinema, with no screens yet:
     - reads `binge_status`'s `plan_shows`;
     - applies the consent rule;
     - sends `holder` and `binge_sync`, with the never-terminal retry.
   - Plans are started by the owner in Curator, from people seen in phase 1's
     events. Without the trail the plan would stall at its budget after a few
     episodes, so window and trail ship together.
3. **Cinema screens.** Start, invite, join, leave, end, the show page, Up next
   and the Home rail, all over `binge_status`.
4. **Runner priority.** The adapter call and the reconcile pass.

## Alternatives

- **Infer the group from history** (ADR 0032's `everyone`). Rejected. One
  sampled episode blocks offloads forever, and renames split a person in two.
- **Make it a Cinema feature.** Cinema would decide what to acquire and what
  to delete. Rejected: Cinema never writes media storage and never talks to
  Runner, and Curator already owns acquisition and offload.
- **Extend the household request tables.** Rejected. Their targets are frozen
  per approval generation, and their failure path is review. Bending them
  would weaken ADR 0030's guarantees for ordinary requests.
- **Use force priority (900).** Rejected: it overrides a paused Runner.
- **Offload faster when space runs out.** Rejected: it trades a deleted
  episode someone may still want for a download that can wait.
- **Name non-member holders, or invitees, to Curator.** Rejected. It names
  people who never consented, and an opaque reference does the job.
- **Trust the event stream alone.** Rejected. One lost `unwatched` could
  delete something unwatched, so the periodic snapshot is the backstop.

## Consequences

- A show nobody has can be watched together starting now, using about
  `lookahead + keep_after + 2` episodes of disk, with the first episode
  minutes to hours away (Usenet, not streaming).
- **Offload becomes automatic for a second reason.** It stays visible in
  Storage (ADR 0032 §1), bounded to files carrying the plan's id, and
  conditional on fresh watch state. Curator's integration doc's line "no
  auto-delete path exists" has been untrue since ADR 0032; it is corrected in
  phase 2.
- **Cinema sends more:**
  - `started` and `unwatched`;
  - anonymous holds;
  - a snapshot every 15 minutes per plan;
  - members' named events without the server-wide setting;
  - `binge_status` polling.

  Its "never sends watch state by default" becomes "never names anyone who did
  not join or opt in".
- **Cost:**
  - Curator: tables for plans, members, targets and holds; a plan id on files;
    a re-keyed `plurx_watched`; one monitor mode; a retry path; a reconcile
    pass; and an adapter call.
  - Cinema: outbox ordering and retry rules, nine event kinds, a `source`
    field on `watched`, one read and the screens.
  - Runner: nothing.
- **Open:**
  - more than one Cinema watching one plan (not now: a plan has one
    connection);
  - per-season placement (still ADR 0020's);
  - auto-approval for trusted members (ADR 0030's later work).
