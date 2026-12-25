# Pipeline contract v2 — one terminal fact per job, one owner per boundary

**Status:** approved design, revised after three adversarial review rounds (r4),
not built · **Supersedes:** curator `docs/archive/plan-integration.md` §3 (contract),
`docs/archive/DOWNLOAD_LIFECYCLE_PROPOSAL.md` §4.1–4.2 (notification/acknowledgement),
runner `docs/CURATOR_DELIVERY.md` (acknowledgement protocol), the "Durable job
control contract (v1)" section of curator `docs/integration.md` · **Decided:**
2026-11-07 (Paul: rewrite the seam; keep the manifest; a post-processing
failure is a failure unless the job itself is marked keep-on-failure) ·
**Written:** 2026-11-07 · **Revised:** r2 after the agent review, r3 and r4
after Astra's two rounds, all 2026-11-07 (log in
`PIPELINE_REVIEW_LOG.md` (project doc))

Companion to `PIPELINE_AUDIT.md` (project doc) (what is broken and why) and
`PIPELINE_REWRITE_PLAN.md` (project doc) (how it gets built) — this
is *the seam itself*: what each application promises the other two, in wire
terms. When the code and this document disagree during the rewrite, this
document wins; after the rewrite ships, the per-repo `INTEGRATION.md` files
are rewritten from it and this file becomes the archive.

The whole contract fits in three sentences. **Runner emits exactly one terminal
fact per job, before it does anything else with the bytes.** **Curator drives
its download row from runner's event stream and uses the poll only to catch
what the stream missed.** **Curator tells cinema what landed through a durable
outbox and reads back whether cinema indexed it.** Everything below is the
consequence of those three.

---

## 1. Vocabulary — the words both sides use for the same thing

| Word | Means | Not |
|---|---|---|
| **job** | one runner download attempt, `JobId` | a release, a title |
| **transfer** | curator's request token — an **opaque string compared by exact equality** (today `t-<rowID or 0>-<32 hex>`, 16 random bytes, minted before the row may have an id, `ports/transfer.go:12`; deployed values must be preserved as-is), runner job param `monarr-transfer`, cinema `correlation_id`. **Every fact about a job carries it, and a fact whose transfer does not match the row is dropped** (§3.2) | a parseable structure; a row id |
| **terminal** | `completed`, `failed` or `cancelled`, **authored by runner**. Emitted once, never revised. A terminal curator writes on its own (`submit`, `lost`, `stalled`) is *provisional* and yields to any later runner fact (§3.2) | held, paused, retrying |
| **held** | runner is waiting on something *environmental* that will come back (storage, space, a password) with a deadline after which **runner** ends it as `failed/hold_expired` | a post-processing error; something curator decides |
| **publication** | a directory under `<completed>/` named `<name>.job-<id>.runner-<gen>` containing only selected files **and** `.runner-manifest.json`, written last as the commit marker. A directory without the manifest is not a publication — curator ignores it, runner's restart reconciliation finishes or unwinds it (§2.5). **During the rollout a v1 delivery record is an equivalent manifest** (§6) | runner's processing dir |
| **publication generation** | `<gen>` — the unit curator imports, notifies and cleans up. One download row may have several (the completed one, a salvage, a late one); each has its own lifecycle (§3.4) | the download row |
| **manifest** | the immutable file list + per-file size + SHA-256 + generation | an acknowledgement |
| **owner** | the one application allowed to delete under a path | — |

Ownership, unchanged from the Oct 22 decision and now enforced on both sides:

| Path | Owner | Exit |
|---|---|---|
| runner `/processing/<job>` | runner | publication or terminal failure → runner disposes per §2.6, **after** any salvage obligation settles |
| runner `/processing/failed/<job>` | runner | retention or explicit delete; **never gates curator** |
| `<completed>/<publication>` | curator, from the moment the manifest exists | **per file**: a file leaves when its placement is recorded or it is superseded; the directory leaves when it is empty (§3.4). Curator never asks runner to delete it |
| library | curator | library operations only |

---

## 2. Runner → curator

### 2.1 Terminal outcome — `job_pp_finished`, once, first, typed at the source

The existing event keeps its name (every consumer already subscribes to it)
and gains a closed outcome. It is emitted **exactly once per job**, **after
the history row is durable and before any disposal, cleanup, salvage or
retention work** on the job's bytes. Nothing that happens to the bytes
afterwards changes the outcome. Two later, non-terminal facts may follow it:
`job_publication_ready` (§2.2, salvage) and the disposal state on the
artifact inventory (§2.6).

```json
{
  "event": "job_pp_finished",
  "job": 2333,
  "name": "Dry.Wind.2020…",
  "category": "movies",
  "transfer": "t-591-a3f9c1",            // == params[monarr-transfer]; absent only for jobs curator did not add
  "outcome": "completed",                 // completed | failed | cancelled
  "reason": null,                         // failed: closed enum, §2.2
  "stage": null,                          // failed: PostStage or "download"|"health"|"fetch"
  "message": null,                        // failed: ≤ 2 KiB human text
  "blames_release": false,                // failed: whether curator should blocklist the release (§2.2)
  "salvage": "none",                      // failed: none | pending — runner will assess and publish usable partial output
  "keep_on_failure": false,               // the job's own flag, echoed
  "fetched": {"success_articles": 1204, "total_articles": 1204, "bytes": 8123456789},
  "publication": {                        // completed only; null on failed (salvage arrives separately)
    "path": "/working/monarr/completed/Dry.Wind…job-2333-url-fabba0b486c9.runner-29c8…",
    "generation": "29c89841a6c050b662dc794671e52708",
    "manifest_digest": "a0acee1d…",        // the deployed runner-manifest-v1 digest, bare hex (IMPL_RUNNER §3.6)
    "files": 2,
    "cross_volume": false                 // true when the payload was copied, not renamed (§2.5)
  },
  "pp_status": "SUCCESS",                 // kept for one release: the legacy history string
  "final_dir": "…",                       // kept for one release: == publication.path
  "params": [["monarr-transfer","t-591-a3f9c1"], …],
  "history_seq": 4412,                    // never 0: the row is written or the event is not sent
  "history_incarnation": "7f3a…"          // the history index's identity (§2.5)
}
```

Rules, each with its reason:

- **One authoritative terminal record, then everything else replays from
  it.** The terminal is first written as a single row in the state database
  (`job_terminals`: job, transfer, outcome, reason, stage, blame, salvage
  obligation, the queue markers to stamp, `emitted_at = NULL`) in **one
  SQLite transaction with the artifact's salvage obligation**. The history
  append (its own durable write, `history.rs:710`), the queue-row markers
  and the SSE emit are then performed *from* that record and marked done on
  it; on boot, any `job_terminals` row with an unfinished step is replayed
  before the post manager, the hold-recovery task or disposal run. Disposal
  checks the record, not the history row. A crash between any two of those
  writes therefore cannot expose a failure in history while leaving disposal
  without its salvage obligation, or stamp the queue without a history row.
- **Write-then-emit, and the write is part of the job.** If the terminal
  record or the history write fails, the job is held `storage_unavailable`
  on stage `persistence` (an environmental hold, §2.3) and retried; the event
  is sent when the write lands. Today the event path has `history_seq: 0`
  documented and unreachable, and every emit site returns early on a write
  failure (`manager.rs:4912, :1551`) — the consumer is left with nothing.
- **Terminal before disposal and before salvage.** Today `FAILURE/HEALTH` is
  emitted only after `handle_failed_job_admitted` (930 lines, 36 silent
  exits) completes (`manager.rs:730-1663`), and on nuc3 the publish step it
  would wait on is median 98 s, p90 14 min. A consumer that needs to pick the
  next release must not wait on runner deciding what to do with the bytes of
  the last one. Salvage, when it applies, is a **persisted obligation**
  written in the same step as the history row; disposal is not eligible
  until it settles (§2.6).
- **Reasons are typed by the producer that saw the error**, not inferred
  later from a status. Today the owner's `final_status` folds a
  write-failure into the health verdict (`owner.rs:7410`, `queue.rs:1825`),
  so a full disk reads as a bad release and gets the release's disposal
  policy. Each producer names its reason: the owner emits `health` (articles
  missing) or `io` (writes failed), the URL fetcher emits `fetch` from its own
  site (`owner.rs:5287`), the PP manager emits the PP reasons.
- **Health and fetch terminals are emitted by the owner**, at the point where
  `job_finished{failed}` is emitted today (`owner.rs:7478`), with the history
  row written in the same step. They never pass through post-processing
  admission (`BeginPostAdmission`, `owner.rs:2507`), which can defer them for
  a restart re-verification pass.
- **`pp_status` and `final_dir` are carried for one release** so a curator
  that has not yet moved to the reducer (§3) keeps working; they are removed
  in the release after both sides ship.
- **`job_finished` is unchanged and still advisory** (download phase ended;
  PP may follow). Curator ignores it, as today.
- **Torrents:** `job_pp_finished` fires when post-processing ends (payload
  ready), exactly as for Usenet. Seed retirement is a later, separate
  lifecycle on the same job and never produces a second terminal. A torrent
  that stops with a partially verified payload is `failed/io` with
  `salvage: pending` (the verified pieces are salvageable).

### 2.2 Failure reasons — closed, typed, with blame and salvage per reason

| `reason` | `stage` | Set when (by) | `blames_release` | `salvage` may be `pending` | Bytes after (§2.6) |
|---|---|---|---|---|---|
| `health` | `health` | articles missing below critical (owner) | yes | **yes** — the current handler already attempts PAR repair and salvage on this path (`manager.rs:897, 955`); 32 of the last 112 on nuc3 fetched *something* | `failure_action`, after salvage settles |
| `fetch` | `fetch` | NZB/URL fetch exhausted (URL fetcher, own site). Carries `fetch_cause`: `gone` (the indexer answered 404/410/403 for *this* item) or `indexer_unavailable` (exhausted through 429/5xx/timeouts/transport, or at once on a 429/503 whose Retry-After exceeds the ladder — an exhausted quota). That quota case also carries `retry_at_unix` (Unix seconds; `retryAtUnix` on the request-admission receipt, the `Failure:RetryAt` marker on history rows): when the indexer said to come back | **only when `cause: gone`** — an indexer outage must not blocklist healthy releases; curator re-queues the want after the indexer's `retry_at` (its own `retry_at_unix`, at most 48 h ahead, else 15 minutes) instead of grabbing an alternative | no | nothing to dispose |
| `par` | `par_verify`/`par_repair` | repair impossible or budget exhausted (PP) | yes | yes | `failure_action`, after salvage settles |
| `unpack` | `unpack` | extractor failed on the bytes, not the disk (PP) | yes | yes | `failure_action`, after salvage settles |
| `script` | `script` | post script non-zero (PP) | no | yes | `failure_action` |
| `publish` | `move`/`publication_verify` | nothing passes selection: unknown kind, missing proof, empty (PP) | no | yes if anything verified | **`park`, always** |
| `io` | any | write failure, digest/size mismatch, missing file, refused permission (owner or PP) | no | yes | **`park`, always** |
| `identity` | any | the evidence disagrees with itself — conflicting yEnc metadata, foreign journal bytes (owner or PP) | yes | no | **`park`, always** |
| `hold_expired` | the hold's stage | an environmental hold (§2.3) passed its deadline (hold recovery) | no | yes | `park` |
| `cancelled` | — | operator delete / curator cancel; `outcome: cancelled`, **emitted by runner's delete path as a real terminal** (curator never infers it from `job_deleted`, which carries no transfer) | no | — | runner's delete semantics |

**A post-processing failure is terminal.** `HoldCause::PostFailure`,
`HoldCause::Io` and `HoldCause::IdentityConflict` are deleted; the paths that
produced them produce `outcome: failed` with the matching `reason`. The one
exception is the job's own flag: a job added with `keep_on_failure: true` (or
the `monarr-keep-on-failure` param) is still *terminal failed* — the event
fires — but runner retains the source under `/processing/failed` with
`Keep` set instead of disposing it. **Keep changes what happens to the bytes,
never whether the failure is reported.** On nuc3, 24 of the last 29 `DELETED`
history rows carry a `held` control — jobs that were deleted while held; a
review hold's only exit.

**`publish`, `io` and `identity` always park, whatever `failure_action` says.**
These are the failures where the bytes are, by construction, intact or
uncertain and the *policy* or the *environment* failed (19 of those 24 held
rows were "no verified media … eligible for publication" on cleanly extracted
releases). Deleting them on a default `failure_action = delete` would turn a
reporting fix into a data-loss regression. Parked sources follow the normal
`failed_retention_days` clock, show their reason and expiry in Files, and
explicit Keep extends them through retention. *(Decision for Paul to look
over: park-always for these three reasons, versus honouring
`failure_action`. Both reviewers recommend park.)*

**`blames_release` decides the blocklist**, not the mere fact of failure. A
local permission fault, a full disk or a selection-policy miss must not
blocklist a good release and spend the re-grab budget across a library;
missing articles, a broken PAR set, a corrupt archive and self-contradicting
post metadata are the release's fault.

**Salvage is a second fact, not part of the terminal.** When `salvage` is
`pending`, runner has persisted a salvage obligation in the same step as the
history row; it then assesses and publishes whatever verified output exists
and announces it with `job_publication_ready {job, transfer, publication}`
(also visible on `/deliveries`, kind `salvage`); if nothing is usable the
obligation settles as `salvage: none` on the artifact. Curator may import a
salvage publication; the *job* is still failed for re-grab purposes. "Exactly
one terminal per job" holds; "exactly one event per job" was never the
promise.

### 2.3 Holds — environmental only, visible, with a deadline runner enforces

`HoldCause` shrinks to the causes that heal without a code change:
`storage_unavailable · capacity · quota · allocation · mount_unavailable ·
missing_tool · engine_unavailable · password_required`.

- **Persisted legacy causes are converted at boot**, before any generic
  handling: a stored `*Control:v1` with cause `io`, `identity_conflict` or
  `post_failure` becomes the terminal disposition §2.2 specifies for it
  (`io`/`identity` → `failed`, parked; `post_failure` → `failed/publish`,
  parked), with the event. Only a cause this build has never heard of
  (`Unrecognized`, written by a newer node) is treated as
  `storage_unavailable`: scheduled retry, deadline, never a dead end.
- A hold is a real status on the native API and SSE: `"status": "held"`. For
  one release the *persisted* status stays `Paused` with `control.lifecycle
  == "held"` as the discriminator (today's representation), and the native
  API/SSE project it as `held`; `JobStatus::Held` becomes the persisted
  variant only after every node runs that release, because a mixed-version
  cluster deserialising an unknown `snake_case` variant fails
  (`lib.rs:483`). The NZBGet-compat shim keeps projecting `paused`.
- carries `control` as today (`*Control:v1` unchanged on the wire: `cause`,
  `stage`, `retry_policy`, `next_retry_at_unix`, `blocked_since_unix`,
  `message`), plus `deadline_in_s` (seconds remaining, relative — hosts do
  not share a clock) and `deadline_unix` for display.
- has a **deadline** — `[post] hold_deadline_secs` (default `86400`;
  `password_hold_deadline_secs` default `604800`) — after which **runner** ends the job
  `failed/hold_expired` with the hold's message, bytes parked. Curator never
  authors `hold_expired` (§3.2): during a partition runner may recover the
  hold and complete the job, and a curator-side guess would then contradict
  the real outcome.
- **never locks its first cause**: a newer hold on a held job replaces the
  control (revision +1). Today the first cause wins (`owner.rs:6542-6546`).
- **keeps today's `manual_pause` rule**: an operator who pauses a held job
  suspends its automatic recovery until they resume it; the deadline clock
  keeps running and is shown.
- emits `job_control_changed` on every control write, as today.

### 2.4 Status and progress — `job_status_changed`, plus `tick`

A new event `job_status_changed {job, transfer, status, stage?, control?}`
fires on every `JobStatus` transition (including into/out of `held` and each
`PostStage`). `tick` stays as the 1 Hz progress snapshot. Curator stops
diffing ticks to discover transitions.

### 2.5 Publication and the manifest — kept, journaled, crash-safe; acknowledgement — removed

- Publication lands at `<completed>/<name>.job-<id>.runner-<gen>/`. The
  `job-<id>` is already in current names; it is what makes two attempts at
  the same release unable to collide, which is what lets curator drop the
  "runner owns failed bytes" hold.
- **Only selected files are published.** Same volume → each selected file is
  `renameat2(RENAME_NOREPLACE)`-moved (with the PR #247 fallback chain for
  mounts that refuse it) into the fresh generation directory; different
  volume → one streaming copy per file that produces the SHA-256 as it
  writes. **The manifest is written last** and is the commit marker. The
  processing directory, now holding only unselected siblings (par2 sets,
  samples, consumed archives), is runner's to dispose (§2.6). This keeps the
  property today's "always stage privately" branch (`relocation.rs:1140-1152`)
  exists for — unresolved siblings never enter `<completed>` — without the
  full copy and the 4–5 hash passes.
- **The move is journaled before it starts.** The relocation intent
  (generation, target directory, every selected file's identity — inode,
  size, journaled digest — and its destination name) is written to the
  artifact operation journal (`relocation.rs` `Operation`) **before the
  first rename**. On restart, reconciliation reads the journal and, for each
  intent without a manifest, either **finishes** the move (files already in
  the target are verified by identity and left; the remainder are moved;
  the manifest is written) or **unwinds** it (files moved back by identity;
  the target removed) — and only one of those, decided by whether the source
  is still complete. Disposal cannot claim either side while an intent is
  open. A crash after the first rename, after the last rename, after the
  manifest, and before the history/delivery writes each leave exactly one
  usable outcome after restart.
- The **manifest** is `.runner-manifest.json`: `{generation, job, transfer,
  created_at, cross_volume, files:[{path, bytes, sha256}], digest}`,
  mirrored in the history row params (`Delivery:Path/Generation/ManifestDigest`
  keep their names). `digest` is the **deployed `runner-manifest-v1`
  algorithm, unchanged** (runner `delivery.rs:161-175`, curator
  `delivery.go:1365-1384`): bare lowercase hex, no prefix. Curator verifies the manifest digest **once**, at
  import, if and only if `cross_volume` is true.
- **There is no acceptance.** `POST /api/v1/deliveries/{id}/accept`, the
  `accepted` state, `Delivery.status`, and curator's ack path are deleted
  (including their uses in `nzbd-cluster`). Runner retires its processing
  source once the manifest is durable and any salvage obligation has
  settled. For one release `accept` answers `200` as a no-op so an old
  curator's retry loop settles instead of retrying a `410` forever.
- `GET /api/v1/deliveries?after=<cursor>&include_accepted=true` stays as a
  **read-only reconciliation feed** of publications (immutable rows: job,
  transfer, path, generation, digest, created_at, kind `completed|salvage`,
  and the manifest body). Curator always passes `include_accepted=true`
  (the flag exists today, `delivery.rs:568`): a row an old curator
  acknowledged before placing its files is exactly the row a new curator
  must still see. Curator reads the feed on the poll to catch a `completed`
  or `publication_ready` it missed; it never drives import on its own when
  the event arrived.
- `GET /api/v1/history?since_seq=<n>` is the reconciliation feed for
  terminals, and its cursor is **`(incarnation, seq)`**: the response carries
  `incarnation` (a random id minted whenever the SQLite index is rebuilt from
  the portable JSONL log, `history.rs:315`, which reassigns rowids) and
  `retained_min_seq`. A consumer whose stored incarnation differs, or whose
  cursor is below `retained_min_seq`, has lost continuity and must
  **reconcile every outstanding transfer individually** through
  `GET /request-admissions/<token>` (which reports the job's outcome and is
  the one lookup that survives a history rebuild) before resuming the cursor.
  `limit=100` without a cursor is no longer how curator reads history.
- `GET /request-admissions/<token>` therefore has exactly two jobs: "did my
  `POST /jobs` with this token land, and as which job id" (during
  `submitting`), and "what happened to this transfer" after a continuity
  loss. It is **not** consulted to settle a terminal in normal operation; the
  event is.

### 2.6 Failure disposal and runner's own cleanup

After the terminal event, runner disposes the processing source per
`[post] failure_action` (`delete` default, `park`, `none`), overridden by the
job's `keep_on_failure` and by the park-always reasons (§2.2), **and only
once any salvage obligation for the job has settled** (`publication_ready`
emitted, or `salvage: none` recorded). The lifecycle override that forces
`Delete` regardless of config (`manager.rs:1054, 4404`) is removed: the
config means what it says.

Disposal is **owned by the artifact record and gated by the terminal
record, not the queue row**: the terminal record (§2.1) names the markers
(`*PP:done`, `*PP:failure-at`, disposition attempts) that are stamped on the
queue row so the normal sweep retires it, and the artifact inventory's
lifecycle tick runs the disposal only when the job's `job_terminals` row
exists with its salvage obligation settled — with its own bounded retry
(30 s/1 m/2 m/5 m, then hourly) and, in cluster mode, its own operation
lease — one node disposes. Disposal state is
visible on `GET /api/v1/artifacts` and the history row param `Failure:Files`
as today, and **nothing downstream waits on it**.

---

## 3. Curator — one reducer, two feeds, publications as the import unit

### 3.1 States

**Download row** (`downloads.state`, on-disk names in parentheses where they
differ):

```
 planned ─▶ grabbed ─▶ submitting ─▶ downloading ─▶ held ─▶ downloading
                           │              │           │
                           │              │           └─(runner: hold_expired)─▶ failed
                           │              ├─▶ completed (downloaded) ─▶ imported ─▶ notified
                           │              └─▶ failed ─▶ (blocklist if blamed) ─▶ next grab on a NEW row
                           └─(runner answered "no such token" for 10 min)─▶ failed{submit} [provisional]
```

**Publication** (new table `publications`, keyed `(download_id, generation)`,
`kind completed|salvage`):

```
 discovered ─▶ importing ─▶ imported | import_failed
                                │
                                ├─▶ notified  (outbox, §4)
                                └─▶ removed   (every file resolved and gone, directory gone)
 per file: pending ─▶ placed{library_path, sha256} | discarded{superseded|duplicate|rejected} | unresolved
```

The download row's `imported` means *its completed-kind publication has
every file resolved*; `notified`, cleanup and salvage imports belong to the
publication. `import_failed` on a publication is terminal for that
publication (a Resolve action; never a re-grab trigger) and the download row
shows it. `held`, `submitting`, `notified` are new row values; `downloaded`
stays on disk and means `completed`; `awaiting_import` is kept only for
`ManualApproval` clients and is the one non-terminal state whose exit is a
person — Activity shows its age and the approve action. `parked_reason`,
`superseded`, `runner_control`-as-gate, `request_token_idempotent`,
`delivery_expected` and the legacy review fences go away; live rows in those
shapes are migrated to `failed{reason: "parked: <old reason>", provisional}`
so the operator sees them once in Resolve instead of forever in Activity, and
a later runner fact can still settle them.

### 3.2 The reducer — facts, identity, "once", and who may author a terminal

`observe(dl, fact)` is the only function that changes a download row's state
from a client observation. Facts come from two feeds and are reduced the same
way.

**Identity.** A fact is admitted only if its `transfer` equals the row's
token; a mismatch is dropped and counted (`monarr_runner_fact_mismatch_total`)
— job ids are reused after a runner state wipe (`next_job_id` is
`max(history)`, `owner.rs:5431`), and the token is the only identity both
sides mint once.

**Once, durably.** The terminal is recorded as an immutable column
(`downloads.runner_outcome`, `runner_outcome_at`, `runner_outcome_seq`), set
by `UPDATE … WHERE id=? AND transfer=? AND runner_outcome IS NULL` — the row
count decides who won between SSE and the poll. **In the same transaction**
the work the terminal implies is written as a uniquely keyed row:
`completed` → a `publications` row (`UNIQUE(download_id, generation)`);
`failed` with a re-grab due → a `replacement_grabs` row
(`UNIQUE(download_id)`) that the grab worker executes idempotently. A crash
between "recorded failed" and "grabbed the next one" cannot lose the grab,
and a replayed `completed` cannot enqueue a second import.

**The history cursor belongs to the ordered history reader alone.** An SSE
event applies its terminal immediately (through the same once-guard) but
**never** moves `runner_history_cursors`; only the poll's
`/history?since_seq` reader advances it, after its page's terminals are
committed, to the last `seq` of that page (history ids have legitimate
gaps after pruning; "contiguous" is the SSE-never-moves-it rule, not a
claim about ids). So if SSE delivers
seq 42 while 41 was lost, 42 is applied now, the next poll still reads 41
(applies it) and 42 (a no-op by the once-guard), and the cursor moves to 42
only then.

**Who authors a terminal.** Runner-authored terminals (`job_pp_finished`,
`/history`, `/request-admissions` outcome) are final. Curator-authored ones
(`submit`, `lost`, and the migrated `parked:` rows) are **provisional**: any
later runner fact for the same transfer re-opens the row and is applied as
if the provisional terminal had not happened. Curator never authors
`hold_expired`: when a `held` row's `deadline_in_s` passes with no runner
fact, the row becomes `held (stale — runner has not reported since <t>)`,
reconciliation is forced on the next poll (`/jobs`, `/history`, then
`/request-admissions/<token>`), and it stays visible until runner answers or
`gone` applies.

| Fact | Source | Effect |
|---|---|---|
| `admitted{job}` | `POST /jobs` response, or `/request-admissions/<token>` while `submitting` | bind handle, → `downloading` |
| `status{status, stage}` | `job_status_changed`, `tick`, or poll `/jobs` | update stage/progress; `held` → `held` with control text and deadline |
| `terminal{outcome, …}` | `job_pp_finished`, or poll `/history?since_seq`, or `/request-admissions` after continuity loss | record once; `completed` → publication row (import now); `failed` → `handleFailure` (§3.3); `cancelled` → `failed{blameless, no re-grab}` |
| `publication_ready{publication}` | `job_publication_ready` or `/deliveries` kind `salvage` | publication row kind `salvage` (import now); download row stays `failed` |
| `gone` | poll `/jobs` has no such job **and** `/history` has no terminal **and** `/request-admissions/<token>` is not found, for `gone_grace` (10 min of *successful* polls — connection errors do not count) | `failed{reason: lost, blameless, no re-grab, provisional}` |
| `reopen{…}` | any runner fact (`/deliveries` row, history row, admission receipt, event) for a row whose terminal is provisional | revert the provisional terminal, apply the fact |

Ordering: a runner-authored `terminal` is accepted from any feed, once;
later `status` facts for a terminal row are ignored. A `terminal` ends a
`held` row unconditionally — there is no revision check between a hold and a
terminal. `acceptDownloadControl`'s refusal matrix
(`download_control.go:14-77`) is replaced by "store the newest control for
display"; the id-reuse case it guarded is covered by the token match above.

### 3.3 Failure → next grab, for every kind

`handleFailure(dl, terminal)` — all inside the terminal transaction except
the grab itself, which the `replacement_grabs` worker performs:

1. Record `fetched` for the budget.
2. Blocklist the **release identity** (indexer + GUID) **only if
   `blames_release`**. `io`, `publish`, `script`, `hold_expired`,
   `cancelled`, `lost` and `fetch{indexer_unavailable}` never blocklist; an
   `indexer_unavailable` failure re-queues the *same* want after the
   indexer's `retry_at` (the existing `RequestBudget` deferral; set from the
   terminal's `retry_at_unix` when Runner names one) and writes no
   `replacement_grabs` row — grabbing an alternative from an indexer that is
   down is the storm, not the fix.
3. **Write the replacement grab** — unless the terminal is `cancelled` or
   `lost` (re-grabbing the release a person just removed is the loop the old
   park prevented; the want stays wanted and the planner's next pass handles
   it), or the row is `ManualAdditional` (one-shot: report and wait), or the
   row belongs to a `ReplacementOperation` (the operation owns the next grab
   and **advances with retained bytes** — it no longer waits on
   `payload_removed` or runner cleanup, `replacement_worker.go:430-447,
   960-968`). Otherwise the worker performs:
   - movie / book: `searchAndGrabBest` for the wantable;
   - episode: `searchAndGrabBest` for each affected episode wantable,
     **excluding season packs**;
   - episodes with no eligible single-episode release: those go to the
     season planner as `failed_acquisition` (the pack-fallback and "import
     only selected episodes" rules live there and are kept) — the planner is
     the fallback, not the path.
4. No custody wait. Runner's disposal of the failed bytes is runner's
   problem; the next attempt publishes under a different `job-<id>` and
   cannot collide.
5. Budget: `regrabSpend` counts **runner-reported fetched bytes only**
   (`fetched.bytes`, else `success_articles/total_articles × size`), and
   only for `blames_release` failures. Import failures, operator deletes,
   `cancelled`, `lost` and local faults cost nothing; the 20-failures ceiling
   per 12 h stays as the backstop against zero-cost loops.

### 3.4 Publication → import → notified → removed, per generation

On a `publications` row (`completed`, `salvage`, or a late one re-opened via
`reopen`): import enqueued immediately from its path. A directory without
`.runner-manifest.json` **or an equivalent v1 delivery record** (§6) is not
imported — logged and re-checked on the next poll, since runner may be
mid-publish. Manifest digest verified once if `cross_volume`. Import runs
file by file (`importDownloadFiles`), recording a **per-file outcome** on the
publication: `placed{library_path, sha256}`, `discarded{superseded|duplicate|
rejected}`, or `unresolved` (an obfuscated name with no episode mapping, a
sidecar with no parent). **Destination conflict policy**, the same for every
kind, and decided by **curator's own acquisition record, never by generation
ids or publication time** — generations are random 128-bit values
(`artifacts/mod.rs:418, :1211`) and an older attempt's salvage can finish
after its replacement imported: each wantable carries `current_attempt`
(the download curator most recently *chose* for it, by its grab/replacement/
upgrade decision). A file from the current attempt is placed under the
normal upgrade rules, replacing a library file from a non-current attempt
(whose publication file becomes `discarded{superseded}`). A file from a
non-current attempt whose wantable is already held by the current attempt is
`discarded{superseded}`. A file whose precedence cannot be established (no
acquisition record for the wantable, or two attempts both marked current by
a migration) is `unresolved` — retained, shown in Resolve, never deleted by
the sweep. A salvage arriving after its replacement imported, or a
replacement arriving after a salvage, both end with one library file and
one retained-or-discarded publication file, in either arrival order.

**In the same transaction** as the publication's last file outcome, the
outbox row for cinema is written (§4) and the download row advances.

**Cleanup is per file and evidence-bound.** Curator deletes a publication
file only when its recorded outcome is `placed` with a `sha256` matching the
manifest, or `discarded`; `unresolved` files are retained and shown in
Resolve; the directory is removed when it is empty. Every deletion
re-checks, in order: the publication generation (the manifest in the
directory still carries the same `generation`), the file identity (size and
manifest digest of the file about to be unlinked), and the **storage
identity** of the root (`StorageChangeReview` / live device identity — a
root whose identity changed is an unmounted mount point and nothing under it
is deleted). The hourly sweep applies the same rule to publications whose
files are all resolved and whose directory still exists. No "ask runner to
delete", no `payload_removed` reconciliation with runner.

**The historical cohort is frozen at cutover.** Every publication directory
that exists when the M2 build first starts (and every v1 delivery record,
accepted or not, that it migrates) is recorded with `cohort = historical`.
Historical publications are discovered, shown and **imported** through the
new path like any other, but **no automatic deletion touches them** — not
`cleanupAfterImport`, not the sweep — until the M7 report has been produced
and Paul has approved the batch that names them; approval sets
`cleanup_approved_at` on each publication, and only then does the normal
per-file rule apply. New publications are `cohort = live` and follow the
normal rule from the start.

The Delivery v1 import path (`delivery.go` discovery → lease → verify → ack →
import), `delivery_cleanup.go`'s receipt-bound deletion batches, the
migration-0040 legacy review cohort (`LegacyAutomaticImportReview` /
`LegacyCleanupReview` as *review* fences, **not** the storage-identity check
they wrap), and the per-row admission-receipt pacing are deleted.
`GET /deliveries` is read by the reconciler only to raise `terminal{completed}`,
`publication_ready` or `reopen` facts.

### 3.5 Visibility, deadlines, and the overdue predicate

| Row / publication state | Deadline (default) | On expiry |
|---|---|---|
| `submitting` | 10 min of runner answering "no such token" (unreachable does not count) | `failed{submit}` (provisional) |
| `downloading` with no `tick` for | 30 min (torrents: 24 h) | reconcile via `/jobs`; absent → `gone` grace |
| `held` | runner's `deadline_in_s` as received + 5 min | **`held (stale)`** + forced reconciliation; never a curator terminal |
| publication `discovered`/`importing` | 6 h from the first start; an environment hold or curator's own interruption (shutdown, drain; no operator cancel on the attempt) clears it and the next start sets a fresh one | `import_failed{stalled}` on the publication; row shows it; a later runner fact cannot change it (it is curator's own work) |
| `awaiting_import` | none — operator-only exit, age shown | — |
| publication `imported` → `notified` | never fails; outbox owns it | — |

**The overdue predicate**, used by the health check `pipeline:overdue` and by
the plan's acceptance checks: `state NOT IN (terminals) AND deadline_at IS
NOT NULL AND deadline_at < now()`, where `deadline_at` is written on every
state entry; plus publications in `discovered`/`importing` older than 6 h.
Its count is `monarr_pipeline_overdue_rows` and must be 0 on a healthy
system; the health check names the rows.

Activity shows the state, the stage, the hold text, and the deadline; System
→ In flight is unchanged. Three durations are exported as Prometheus
histograms **and** persisted per transfer in `pipeline_timings` (so a
last-24 h p95 is a query, not a scrape artefact), shown on System →
Connections: `monarr_failure_to_next_grab_seconds` (runner terminal received
→ replacement grab submitted), `monarr_runner_done_to_import_seconds` (runner
terminal received → publication `imported`), and
`monarr_import_to_cinema_visible_seconds` (publication `imported` → cinema
reports the expected paths placed, §4.2). Imports still waiting are reported
as a separate count, never silently excluded from the percentile.

---

## 4. Curator → cinema

### 4.1 Outbox, not bus — one sub-delivery per directory

`ImportCompleted` no longer travels over the in-memory bus (`bus.go:59`,
32 slots, drop on full). In the publication's completing transaction, **one
`notifier_deliveries` row per `(notifier, publication, directory)`** is
inserted with a stable idempotency key
`<transfer>/<generation>/<dir-hash>` and the list of media paths the import
placed under that directory. The dispatcher drains rows independently — the
20 s dispatcher deadline (`deliver.go:130`) applies **per sub-delivery**, so
three slow directories cannot starve each other or repeatedly re-post the
first two. Backoff `5 s → 30 s → 2 m → 5 m → 15 m → 1 h`, then hourly,
**without end** for transient failures; permanent only on `401`/`403` (key),
`400` (body shape). A `422 path_outside_roots` settles that sub-delivery as
skipped. `429`, `503 path_unreadable`, connection errors and timeouts are
transient. Today the
queue gives up after `5s, 30s, 2m` (`deliver.go:30-34`) and classifies `429`
as permanent (`plurx.go:196`).

### 4.2 The request, and reading the answer

Body unchanged (`path · ids|series|book · hint · correlation_id · source`).
Four additions:

- `"request_key": "<idempotency key>/<attempt>"` — cinema returns the
  **same** `request_id` and result for a repeated key (§5.1), so a lost
  response does not create a second scan request. The sub-delivery carries
  an **attempt number**: the key is reused after an *ambiguous* outcome (a
  timeout, a connection error, no response) and **advanced** after a
  *confirmed retryable* result (a `scanned` result that did not place the
  expected file, a `503 path_unreadable`, a `failed` request), so a retry
  after the file has been restored or the share remounted gets a fresh scan
  instead of the cached skip.
- `"expected_files": [{"path": …, "bytes": …, "mtime_ns": …}]` — the media
  files this import placed under `path`. Cinema **re-probes these paths
  regardless of its size+mtime cache** (`scan/mod.rs:1481` skips the probe
  when both match an existing record, which cannot tell a same-path
  replacement with equal size and whole-second mtime from the old file) and
  reports each as `placed{item_id, bytes, mtime_ns}`, `skipped{reason}` or
  `missing`.
- `"wait_ms": 10000` — cinema may hold the request up to this long and answer
  `200 {"status":"scanned", "items":[…], "files":[…]}` if the targeted scan
  finishes; otherwise `202 {"status":"queued","request_id":…}` as today.
- On `202`, curator **polls** `GET /api/v1/scan/requests/{request_id}` on the
  outbox schedule until `scanned` or `failed` (bounded: 30 min, then the
  sub-delivery is `warning` with cinema's `waiting_on`, not `failed`). The
  `scan:trigger` scope is allowed to read **requests it created** (matched by
  key id, stored on the request).

A sub-delivery is **`visible`** only when every expected file comes back
`placed` with matching `bytes` and `mtime_ns`. A `scanned` result that
indexed an old sibling and skipped or missed the new file is `warning:
expected <path> not placed (<cinema's reason>)`; the attempt advances, it is
retried on the schedule and surfaced after 30 min. The delivery log row shows
`visible → plurx item <id>` with the real item id, or the exact `waiting_on`
/ skip text from cinema.

### 4.3 Path check at setup

The notifier's **Test** sends the configured library roots (from Settings →
Library) as `"probe_paths"` on the connection-test request; cinema answers
which it can `stat` (§5.3). The Test reports unreadable and out-of-scope
roots as coverage information on a successful connection. Cinema checks
its current roots on each delivery. On an old cinema, `path` is required
(`scan.rs:44-47`) and the pinned Axum JSON extractor rejects the missing
field with a **`422`** whose body is the extractor's own message — not the
handler's `{"error": "path is not under any library root", "roots": […]}`
422. The Test distinguishes them **by body** (`roots` present ⇒ the handler
spoke; absent ⇒ the extractor did), falls back to today's
`/monarr/connection-test` probe on the extractor case, and reports that path
checking needs a newer cinema; the compat test exercises the real old
handler, not a stub.

### 4.4 Moves — `removed_paths`, `gone`, operation-keyed sub-deliveries (amendment, 2026-11-11)

Needed by curator [ADR 0027](adr/0027-rematch-file-moves.md) (Re-match). A
Re-match moves files between folders; cinema must drop the old entry, but a
scan of a folder that no longer exists is `503 path_unreadable`, retried
forever, and a full scan to find it is not acceptable.

#### Sub-delivery keyed by operation (amends 4.1)
A move writes one `notifier_deliveries` row per `(notifier, operation,
request path)` with key `op/<operation-id>/<dir-hash>` (`dir-hash` of the
request path), in the commit transaction. Publication sub-deliveries are
unchanged (`<transfer>/<generation>/<dir-hash>`). Backoff, attempt and
`request_key` rules are the same. No publication id (`publication_id = 0`,
`operation_id` column added).

#### Request

Body as today (`source: "monarr"`), plus `"event": "moved"` and:

- `"removed_paths": ["/lib/movies/Dune (1984)/Dune.1984.mkv", …]` — files
  (or a folder, once emptied and removed) that no longer exist. Each must be
  under `path`. Max 64 per request (as `expected_files`), then more requests.
  Because such a request is probe-only, curator splits `expected_files`
  across the same requests too, so every expected file is probed.
- `"expected_files"` as today, the files now at the destination.
- `path` is the **common parent** of every expected and removed path, which
  must be a library root or below one. If the old and new folders sit under
  different roots, curator sends one request per root, each carrying only
  its own expected and removed paths.

**Probe-only.** Curator sends `"probe_only": true` on **every** chunk of a
moved request, including a chunk that carries only `expected_files` (no
`removed_paths`). Cinema then probes exactly the `expected_files` and
`removed_paths`; it does **not** walk the rest of `path` (this narrows 5.1's
"other files under `path` are scanned as today" for these requests). The
root is never full-scanned.

**Answer.** `files` gains, one entry per removed path:
`{"path", "state": "gone", "item_id": N}` (stat says absent, cinema had it,
file record removed; the item is removed too if it has no files left),
`{"path", "state": "unknown"}` (absent, cinema never had it),
`{"path", "state": "present", "reason": R}` (still exists; nothing removed;
`R` is `exists`, `symlink_in_chain`, `case_variant` or `reappeared_before_removal`),
`{"path", "state": "retained", "item_id", "reason", "code": C, "retryable"}`
(cinema kept the record on purpose; `C` is one of the codes below). Existing `placed|skipped|missing` for expected files is unchanged.

**Not `path_unreadable`.** A removed path that does not exist is the
expected case. `503 path_unreadable` applies only when `path` itself, or the
chain from `path` down to the removed path, fails with `EIO`, `ENOTCONN` or
an unmounted mount point; then nothing is removed (an unmounted share must
not read as "everything gone"). `422 path_outside_roots` is unchanged.

**Retained codes and what curator does with each answer.**

| Answer | Curator |
|---|---|
| `gone`, `unknown` | satisfied |
| `retained` / `expected_not_placed`, `prune_bound`, `conversion_hold` | transient: `warning`, attempt advances, retried on the schedule, surfaced after 30 min |
| `retained` / `root_identity_unset`, `root_identity_mismatch` | lasting: delivery `warning: cinema kept <path>: <reason>; it will drop it at its next full scan`; not retried |
| `retained` / `record_kept` | lasting: delivery `warning: cinema kept the record of <path>: <cinema's reason>`; not retried (no promise about a later scan) |
| `retained` / any other code | `retryable: true` retries like a transient code; otherwise lasting, with cinema's `reason` text |
| `present` / `exists`, `symlink_in_chain`, `case_variant` | lasting: delivery warning in plain words (`cinema still has <path>`, `cinema found a symlink on the path ... and kept the entry`, `the path ... differs only in case on cinema's filesystem`); not retried |
| `present` / `reappeared_before_removal` | transient: retried on the schedule |

**`visible`** when every expected file is `placed` with matching bytes and
`mtime_ns` **and** no removed path is held by a transient `retained` code. A
lasting warning rides on the visible row (`visible; warning: …`); the
Re-match status panel's cinema line shows the same text. An unrecognised
`code` is retried only when cinema marks it `retryable`. Lasting warnings are
stored structurally on the sub-delivery (`file_results_json`, entries with
`state` present or retained and a `warning`); the panel reads them from there.

#### Notifier event `moved`

`ports.Notification.Event` gains `moved`. `ImportInfo` gains `RemovedPaths
[]string` and `FromItemID`; `ExpectedFiles`, `Dirs`, `Kind`, `TmdbID`
describe the target. Chat notifiers render one message; plurx maps it to the
request above. The `ids`/`series` hint applies to the folders holding
`expected_files` only. Governed by the notifier's `OnImport` flag.

#### Capability (amends 5.3)

The connection-test answer adds `"features": ["removed_paths"]`. Curator
stores it on the notifier at Test and re-reads it before the first `moved`
send of a session.

#### Compatibility (amends 6)

| Curator | Cinema | Behaviour |
|---|---|---|
| new | old | `features` absent (or, as a backstop, an answer to a request with `removed_paths` has no `files` entry for each removed path). Curator then **does not send `removed_paths`**: it sends the new folder as a plain import-shaped scan (an old cinema would otherwise full-scan the root) and marks the removal part `warning: cinema does not support removed paths; the old entry stays until its next scan`. The sub-delivery is `visible` for the new files only. Status panel and history show that line; the Re-match preview warns before it runs. Not a failure, no retry loop. |
| old | new | `removed_paths` never sent; nothing changes |

Rollout: **every cinema node is upgraded before curator sends
`removed_paths`.** A cinema without `probe_only` would walk `path` on a chunk
that carries only expected files; curator gates on the `removed_paths`
feature, which the upgraded cinema advertises only together with `probe_only`.
Curator 0.48.0 after it.
Compat test exercises the real old handler, as 4.3 does.

### 4.5 Offload — `offloaded_paths`, the `offload` event and Get it back

Needed by curator [ADR 0028](adr/0028-offload.md). An Offload deletes a
title's files on purpose and keeps the title. Cinema must keep the title, its
poster and its **watch history** and grey it out, not drop it as a move does.

#### Request

Same shape and rules as 4.4 (operation-keyed sub-deliveries
`op/<operation-id>/<dir-hash>`, `path` the common parent under a library
root, max 64 paths per request then more requests, **`probe_only: true` on
every chunk**), with `"event": "offload"` and
`"offloaded_paths": [...]` in place of `removed_paths`. Curator writes the
sub-deliveries in the Offload's start transaction **held**, and releases
them when the last file has been deleted, so cinema never sees a path that
still exists.

#### Answer

One entry per offloaded path: `{"path", "state": "offloaded", "item_id": N}`
(stat says absent, cinema had it: the item is kept, marked offloaded, watch
state untouched), `{"path", "state": "unknown"}` (absent, cinema never had
it), `{"path", "state": "present", "reason": R}` (still exists; nothing
changed; same reasons as 4.4), `{"path", "state": "retained", ...}` as 4.4.
Curator treats any answered state other than `present` and `retained` as
satisfied, and handles `present` and `retained` exactly as in 4.4.
`503 path_unreadable` keeps its 4.4 meaning (an unmounted share is not
"offloaded").

Cinema finds the item again **by its ids** when the files come back, never by
title, so a re-acquired title is never a duplicate. The offload marker is
stored in a form an older cinema binary refuses to read, which is why curator
checks the feature first.

#### Capability

`features` (5.3) gains `"offload"`, advertised only together with
`probe_only` and `removed_paths`. Curator stores the features on the notifier
at Test and re-reads them before an Offload's send. The request is always written as
event `offload` with `offloaded_paths`; the downgrade below happens at send time from
the features read then, never from those at Start.

| Curator | Cinema | Behaviour |
|---|---|---|
| new | with `offload` | `offloaded_paths`, event `offload`. |
| new | `removed_paths` only | Curator sends plain `removed_paths`; cinema will drop the title and its watch history. The Offload dialog says so beforehand (advisory, never a gate). |
| new | neither | Nothing is sent; a full scan would prune the same way. The delivery settles with a lasting warning, `cinema not told: it supports neither offload nor removed paths; its next full scan drops the title`, and is never reported as visible ("In cinema"). |
| old | new | Never sent. |

Rollout: upgrade cinema before curator's first Offload; the Dev tab shows
whether each cinema notifier advertises `offload` and when that was read.

### 4.6 Get it back — the `reacquire` webhook event

Cinema's *Get it back* calls `POST /api/v1/webhooks/plurx`:

```json
{"event":"reacquire","kind":"season","tmdb":95396,"season":2,"user":"paul"}
```

- `kind` is `movie`, `show`, `season` or `episode`. Ids as for `watched`:
  a movie by its tmdb or imdb id; a show, season or episode by the **show's**
  tmdb or imdb id plus `season` (season, episode) and `episode` (episode).
  `user` is cinema's user, for the log.
- **Ids only.** No ids is `400`; a `season` or `episode` without its numbers
  is `400`; an unknown `kind` is `400`. A title curator does not have is `200
  {"matched": false, "state": "not_found"}`.
- Clears offloaded inside the scope, monitors it, cancels the Offload's
  unconfirmed cinema requests and searches at the current profile (a season
  pack-first). It answers at once; the search runs in the background.
- **Idempotent.** Asking again answers where the title stands.
- Answer: `{"matched": true, "mediaItemId": N, "state": S}` with `S` one of
  `searching`, `downloading`, `importing`, `on_disk`, `not_offloaded`,
  `offloading`, `offloaded`, `not_found`. While an Offload of that scope is
  running (deleting or stopping) the answer is `offloading` with a message:
  nothing came back yet. `offloaded` means still offloaded and the Re-acquire
  has not started (the title was busy past a short bounded wait: ask again).
  `not_offloaded` is the title's state when nothing in the scope is offloaded
  and nothing else applies. The call never hangs on a held title.
- An old curator answers without `state`; cinema treats that as "asked".

This is the one event that makes curator act. It only brings files back.

### 4.7 Reading curator's state — `reacquire_status`

`{"event":"reacquire_status", ...}` with the same ids reads the same answer
and changes nothing. A still-offloaded scope answers `offloaded` ("still
offloaded"), or `offloading` while an Offload of it is running; otherwise `downloading` / `importing` while a grab for the scope
is in flight, `on_disk` once every episode (or the movie) has a file,
`searching` while it is wanted. Cinema passes it through.

### 4.8 Binge — watch signals and `binge_status` (proposed)

Needed by curator [ADR 0033](adr/0033-binge-plans.md). Phase 1 (identity on
every event, `started`, `unwatched`, `source`) is built in curator 0.60.2.
Curator 0.61.0 answers every plan event below, `binge_sync` and
`binge_status`. Curator 0.63.0 acquires for plans: every regular episode is
in `episodes` (`downloading`, `searching`, `waiting_space` and
`not_in_window` included), and `waiting` can be `floor` or
`pack_over_budget`. Curator 0.64.0 offloads behind the group (ADR 0033 §5)
and adds the `kept` reason `sync`.

#### Delivery

Every event below except `binge_status` goes on cinema's durable watched
outbox, to the same endpoint with the same key. Curator answers each one the
way it answers `watched`: ids only, and a title it does not have is `200
{"matched": false}`.

For events about a show with an open plan, the outbox follows four rules:

1. **Same transaction.** The event is enqueued in the same transaction as the
   write that caused it.
2. **Retried until it lands.** Transport errors and 5xx are retried with
   capped backoff and never marked failed. A 4xx is still terminal and shows
   on the Curator card.
3. **In order.** Delivery is head-of-line per `(user_id, show)`.
4. **Sequenced.** Every event carries `at` (unix seconds) and `seq`, a
   counter that only increases per `(user_id, show)`, the same key as rule 3.
   Curator drops an event whose `seq` is not newer than the last it applied for
   that user and show.

The outbox delivers in seconds, not synchronously. Cinema shows a plan event
as *asked*, and learns the result through `binge_status`.

#### Identity on every event (amends `watched`, 4.6, 4.7)

- Every event gains `issuer` (cinema's issuer UUID), `user_id` (the user's
  permanent wire UUID), `at` and `seq`. `user` stays, for display.
- Curator keys people by `(issuer, user_id)`, never by `user`.
- `issuer` must match the connection the API key belongs to. A plan event
  whose issuer does not is answered `403`. A watch event whose issuer cannot be
  verified is kept by username, like an old cinema's, because a 4xx would make
  cinema drop the watch for good.
- `seq` gates watch events per person and episode: one not newer than the
  last applied to that episode is answered `{"matched":true,"applied":false}`.
- An event without `user_id` comes from an old cinema. It is recorded as
  before and never counts toward a plan.

#### Watch signals

```json
{"event":"started","kind":"episode","tmdb":95396,"season":1,"episode":7,
 "at":1765600000,"seq":812,"user":"paul","user_id":"9c1e…","issuer":"4f0a…"}
{"event":"unwatched","kind":"episode","tmdb":95396,"season":1,"episode":5,
 "at":1765600000,"seq":44,"user":"sam","user_id":"77b2…","issuer":"4f0a…"}
{"event":"holder","kind":"episode","tmdb":95396,"season":1,"episode":4,
 "at":1765600000,"holder_ref":"h_3be1…","finished":false,"issuer":"4f0a…"}
```

- **`started`** is sent once per user, episode and watch-through, when
  playback first passes 2 minutes or 5% of the runtime, whichever is earlier.
  A later `watched` closes that watch-through. A rewatch sends `started`
  again, and the episode is held while it is open.
- **`unwatched`** is sent on mark-unwatched, and when a member undoes *Skip
  this episode* on an episode they have not watched. Curator stops counting
  that user's watch of the episode. For the undo cinema adds
  `"skip_undone": true`, and from 0.67.4 Curator drops the skip as well
  (amended 2026-12-24); an older Curator keeps it. Without the field a skip
  stays, as it does in cinema.
- **`skipped`** is sent when a member chooses *Skip this episode*. The episode
  stops waiting for them at once. Without it, an episode behind their most
  recent watch stops waiting 7 days after their earliest watch of a later
  episode; their next episode and everything after it never stop waiting by
  time.
- **`watched`** gains `source`: `playback` or `mark`. A mark-watched waits
  1 hour before it can cause an offload, so a mistaken *mark season watched*
  can be undone. A playback watch has no wait.
- **`holder`** is for a non-member's playback on a show with an open plan.
  - It is sent at `started`, then at most every 24 h while their progress
    moves, and with `finished: true` at the end.
  - `holder_ref` is an HMAC, under a key only cinema holds, of the plan id and
    the user. It is stable per person and plan, and names no one.
  - Curator holds the episode while any `holder_ref` on it is unfinished and
    has progressed in the last 21 days. A delivery older than the last one
    applied for that hold (by `at`) never changes `finished`.

**Which events cinema sends:**

| Who | Show | Sent |
|---|---|---|
| Plan member | that plan's show | All named events, whatever the server-wide setting. Joining was the consent. |
| Anyone else | a show with an open plan | `holder`, always. Named events only if the setting is on, as today. |
| Anyone | any other show | As today: named `watched`, plus `started` and `unwatched`, only if the setting is on. |

#### Plan events

```json
{"event":"binge_start","kind":"show","tmdb":95396,"from":{"season":1,"episode":1},
 "invitations":1,"at":1765600000,"seq":45,"user":"sam","user_id":"77b2…","issuer":"4f0a…"}
{"event":"binge_join","plan_id":41,"invitation":"inv_7c…","from":{"season":1,"episode":1},
 "at":1765600000,"seq":3,"user":"mia","user_id":"5d90…","issuer":"4f0a…"}
{"event":"binge_leave","plan_id":41,"at":1765600000,"seq":9,"user":"mia","user_id":"5d90…","issuer":"4f0a…"}
{"event":"binge_end","plan_id":41,"at":1765600000,"seq":51,"user":"sam","user_id":"77b2…","issuer":"4f0a…"}
```

- **`binge_start`**
  - The sender becomes the requester, an active member from `from`.
  - `invitations` is a count. Cinema keeps who was invited to itself, and
    Curator learns an invitee only when they accept.
  - If the show is not in curator's library, curator resolves it by id from
    its metadata provider.
  - A show that already has an open plan is not given a second one; the
    existing plan stands.
- **`binge_join`**
  - With an `invitation` id: accepts the invitation, if the approval allows
    one more.
  - From a paused member: they become active again, and `from` may move.
  - From someone the owner removed, or whose join the owner declined: a
    join request, whatever the plan and with or without an `invitation`,
    until the owner says yes; repeating it changes nothing (amended
    2026-12-20). `open_plans` does not list that plan for them. A removed
    requester let back in is no longer the requester.
  - For a plan the owner opened (`"open": true` on `binge_status`): anyone
    on the connection becomes active at once, with no owner decision and no
    invitation used. Opening it was the owner's approval (ADR 0033 §2).
  - From anyone else: a join request, `pending_approval` until the owner says
    yes.
- **`binge_leave`** takes effect at once and is always allowed. Cinema also
  sends it when a cinema user is deleted. For an episode the person is part-way
  through, cinema sends their `holder` ahead of the leave; Curator holds that
  episode for 1 hour after a leave in case it has not (amended 2026-12-24).
- **Removal** is the owner's, in Curator, and sends Cinema nothing. The
  removed person is no longer in `members` and gets no member details.
  Removing the last member of a plan Cinema asked for ends it, as if the
  owner had ended it.
- **`binge_end`** comes from the requester, or from a cinema admin, who sends
  their own identity with `"admin": true`. Anyone else gets `403`.
- **`admin`** (optional, on plan events and `binge_status`): cinema asserts
  the sender is a cinema admin. Curator trusts it as far as the identity
  itself (cinema holds the API key), and only with a verified identity.
- **Idempotent.** Repeating an event changes nothing.

#### `binge_sync`, a snapshot

```json
{"event":"binge_sync","plan_id":41,"at":1765600000,"issuer":"4f0a…",
 "members":[{"user_id":"9c1e…","seq":812,"from":{"season":1,"episode":1},
             "watched":[[1,1],[1,2],[1,3],[1,4],[1,5],[1,6]],"skipped":[],
             "in_progress":[[1,7]]}]}
```

- Cinema sends a snapshot every 15 minutes per open plan.
- Each member entry carries that user's `seq` for the show when the
  snapshot was built. Curator ignores an entry older than the last `seq` it
  applied, so a snapshot built before an `unwatched` cannot undo it.
- Curator offloads an episode only when, for every required member, their
  own snapshot entry was received under 1 hour ago, and it and the applied
  event state both say they watched it. Entries for people who are not
  current members are not kept.
- From 0.67.4 (amended 2026-12-24) the entry must also back an episode the
  member no longer waits for (listed in `skipped` or `watched`, or a later
  episode in `watched`), and an episode any member's entry lists in both
  `watched` and `in_progress` (a rewatch) is not offloaded. `in_progress`
  alone says little: it has no age.

#### `binge_status`, a read

```json
{"event":"binge_status","kind":"show","tmdb":95396,"user_id":"9c1e…","issuer":"4f0a…"}
```

It is a direct call, not on the outbox, and it changes nothing. It answers the
plan for that show:

```json
{"matched":true,"plan_id":41,"state":"active","waiting":null,
 "requested_by":{"user_id":"77b2…","user":"sam"},"approver":"Paul",
 "lookahead":3,"keep_after":1,"pause_days":21,
 "lead":{"season":1,"episode":7},"trail":{"season":1,"episode":5},
 "members":[{"user_id":"9c1e…","user":"paul","state":"active",
             "next":{"season":1,"episode":7},"pauses_at":null}],
 "episodes":[{"season":1,"episode":5,"state":"kept","reason":"keep_after"},
             {"season":1,"episode":6,"state":"kept","reason":"waiting_for",
              "waiting_for":["77b2…"]},
             {"season":1,"episode":9,"state":"downloading","progress":0.62},
             {"season":2,"episode":1,"state":"not_aired","air_date":"2027-01-08"}]}
```

**Field values:**

- **`open`:** true when the owner turned binge on for the show (ADR 0033
  §2): anyone on the connection joins at once. Such a plan has no requester,
  so `requested_by` is null. *(Amended 2026-12-19; the `invited` field and
  `waiting: invited` of 0.65.0 are gone.)*
- **Episode `state`:**
  - `offloaded`
  - `kept`, with a `reason`:
    - `keep_after`
    - `waiting_for`, with user ids
    - `wait`
    - `skip_wait`
    - `in_progress`
    - `held`, which names no one
    - `sync`: the watch rules let it go, but Curator has no `binge_sync`
      entry under an hour old for every required member that agrees, so
      it is not offloaded (cinema unreachable, or a snapshot not yet
      sent). Added in curator 0.64.0.
    - `offload_unavailable`: the watch rules let it go, but an offload
      would make cinema drop the title's watch history (cinema does not
      advertise the offload feature), so no plan offloads. A `complete`
      plan then ends. Added in curator 0.64.0.
  - `ready`
  - `downloading`, with `progress`
  - `searching`
  - `waiting_space`: in the window, not admitted yet (the plan's budget,
    or its store's free-space floor; `waiting` says which). At the budget
    only the next episode of each member the trail waits for is still
    admitted, never at the floor; the lead stalls.
  - `not_aired`, with `air_date`
  - `not_in_window`: aired, not on disk and outside the window (beyond the
    lead, or before everyone's starting point), so the plan does not
    acquire it now (added in curator 0.63.0)
- **`waiting`:**
  - null
  - `space`
  - `floor`
  - `approval`
  - `pack_over_budget`
  - `library_blocked`: what the library holds at the destination refused a
    plan grab's import; another release would meet the same verdict, so
    the episode is searched again only daily (added in curator 0.63.0)
  - `group`, with `waiting_for` naming the members the episode after the
    trail still waits for
  - `join`: a plan the owner opened that nobody is in (state `dormant`).
    Anyone on the connection may join it.
- **Bytes are never included.**
- **`members` and `waiting_for`** are included only when the asker is a
  member, the requester or a cinema admin (`"admin": true` on the read).
  Anyone else sees the state and the episodes.

**Other forms of the read:**

- Without a plan, it answers `{"matched": true, "state": "none", "defaults":
  {"lookahead":3,"keep_after":1,"pause_days":21}}` for the start dialog.
- To the person whose own request the owner declined in the last 7 days, while
  the show has no newer plan, it answers `{"matched": true, "plan_id": 41,
  "state": "declined", "declined_reason": "…", …}` with `requested_by`,
  `approver` and `defaults`, but no `members` or `episodes`. Everyone else,
  an anonymous read included, gets `none`: the reason is written to that
  person. (Added in curator 0.67.5.)
- Without `tmdb`, it answers `{"matched": true, "state": "ok", "plans": [...],
  "open_plans": [...], "plan_shows": [...]}`:
  - `plans` holds the asker's open plans in the short form (no `episodes`).
  - `open_plans` (added 2026-12-19) holds, in the same form, the plans the
    owner opened that the asker is not in. Their `binge_join` for one of
    those (no `invitation` needed) makes them a member at once, without
    the owner.
  - `plan_shows` holds the ids of every open plan's show. Cinema needs them
    to apply the consent rule and to know when to send `holder`.

Cinema polls this read while a show page, Up next or the Home rail is on
screen, at most every 30 s, and refreshes `plan_shows` at least every
5 minutes. It never blocks playback on it.

A curator without binge support answers any unknown event `200 {"matched":
false}`. **A reply without `state` therefore means no binge support**, and
cinema shows no binge UI.

#### Capability

`features` (5.3) gains `"binge"` when cinema sends the identity fields,
`started` and `unwatched` with the delivery rules above, and `holder` and
`binge_sync`. Curator offers the binge controls for a connection only then.
The Dev tab says why they are absent; this is advice, never a gate.
Rollout: cinema first, then curator.

---

## 5. Cinema

### 5.1 `POST /api/v1/scan` and the targeted job

- Accepts `request_key`; a repeated key returns the existing request
  (`200`/`202` with the same `request_id` and result) — the request record
  carries the key and the creating key's id. A key with a new attempt suffix
  is a new request.
- Accepts `expected_files`; those paths are **probed unconditionally** (the
  size+mtime short-circuit at `scan/mod.rs:1481` is bypassed for them) and
  reported per file as `placed{item_id, bytes, mtime_ns}` / `skipped{reason}`
  / `missing`. Other files under `path` are scanned as today.
- Honours `wait_ms` (cap 15 s): wait on the request's completion notify, then
  answer 200 or 202. `200` includes `files` (the per-file report above) and
  `items`.
- **Typed path outcomes.** Containment is decided **lexically first**: a
  request path that is not under any configured root (after normalising `..`
  and symlink-free prefix matching) is `422 {"code":"path_outside_roots"}`,
  which Curator records as skipped. A path under a root that cannot be canonicalised or `stat`ed
  right now (unmounted share, `EIO`, `ENOTCONN`) is `503
  {"code":"path_unreadable", "retry_after_s": 60}`, transient. Today both are
  the same 422 (`scan.rs:113-125, 279-280`), so an unmounted share discards a
  valid notification permanently.
- `GET /api/v1/scan/requests/{id}` readable by the creating key and returns
  `waiting_on` while queued: `full_scan:<library>` · `heavy_lane:<holder>` ·
  `root_unreadable:<path>` · `queue_position:<n>`.
- **Targeted requests are their own job kind**, `library:targeted:{library_id}`,
  separate from the full-scan job they share today
  (`library_work.rs:292-387` coalesces both into one claimed job). The
  targeted job claims with a **probe admission** — `stat` + `ffprobe` on the
  named files, no `transcode.admit_fragment()` (`background_jobs.rs:2700`) —
  and runs **ahead of a *pending* full scan** of the same library. Against a
  **running** full scan it does not run concurrently: both job kinds take
  the **per-library mutation fence** (`background_jobs_domain.rs:30-32`), so
  the full scan's final known-minus-seen reconciliation (`scan/mod.rs:887-932`)
  cannot prune an item a concurrent targeted scan just inserted; the targeted
  request waits with `waiting_on: full_scan:<library>` and runs the moment
  the fence is released. No preemption in this round; a safe yield point
  (between directories) is a later improvement if full scans prove long
  enough to matter. Fragment index, DV title scan and cache work for the new
  item stay on the heavy lane, as today. This is a store change (`key_id`,
  `request_key`, `waiting_on`, `placed_paths` on the request record, in both
  the SQLite and the hiqlite catalogues), not a flag.
- The UI's Jobs panel lists a waiting targeted request with its `waiting_on`,
  and a Cancel.

### 5.2 Reconcile

`scan_interval_mins` default becomes `360` for **new** libraries. Existing
libraries at `0` are preserved; Settings offers a one-click opt-in to 360 on
each and a one-line notice reading: "Never: a missed notification is found
only by a manual scan, or at startup if *Scan libraries at startup* is on
(it is off by default)." *(Decision for Paul to look over: both reviewers
recommend preserve-and-opt-in over a silent migration.)*

### 5.3 Connection test

`POST /api/v1/scan` with `"probe_paths": [...]` and no `path` answers
`200 {"roots": [...], "visible": [...], "missing": [...]}`; needs
`scan:trigger`. Probe paths are accepted only when each is a configured
library root or a descendant of one; anything else is reported as
`outside_roots`, never `stat`ed. The answer includes `"features": [...]`
with supported capabilities such as `removed_paths`, `probe_only` and `offload`.
Specify 1–64 paths per request. Curator checks longer root lists in batches
and uses `["/"]` when it only needs to read capabilities. This connection test starts no library scan.

### 5.4 Not in this contract

The mark-bad / replace API (`BAD_DOWNLOAD_API.md`) is unchanged: a draft, not
implemented on either side, and out of scope until the three goals above hold
in production for two weeks.

---

## 6. Compatibility and rollout order

Each application must be deployable one at a time; the matrix below is what
makes that true and is tested in each repo's compat suite.

**The v1 adapter.** Until runner's M3 ships, publications carry no
`.runner-manifest.json`; they carry a v1 delivery record (`/deliveries/{id}`
with its manifest). Curator's importer takes its manifest from **either**
source through one adapter (`publicationManifest(dir) → manifest`), preferring
the file, so a `completed` terminal from an M1 runner imports through the
new path, the 232 publications already on nuc3 import through the new path,
and a curator rollback to the pre-M2 build still sees the v1 record it
expects. Runner keeps writing the v1 delivery record for one release after
M3 for the same reason.

**Unfinished v1 work migrates, it is not dropped.** The old curator
acknowledges a delivery *before* placing its files (`delivery.go:679`); a
crash after the ack leaves an accepted publication with no library copy,
which runner's default discovery omits (`delivery.rs:568`) and whose local
retry the M2 build no longer schedules. So the M2 migration converts every
local v1 receipt (`runner_deliveries` and its per-file journal) into a
`publications` row with the per-file outcomes it had reached (`placed`
where a placement was journaled, otherwise `pending`), cohort `historical`,
and curator reads `/deliveries` with `include_accepted=true` from then on.
An accepted-but-unplaced publication therefore imports through the new path
on the first poll after upgrade. Tested with an advanced cursor and an
accepted, partially placed publication.

| Runner | Curator | Works because |
|---|---|---|
| old | new | curator's reducer accepts the legacy `job_pp_finished` (`pp_status` prefix → outcome, `blames_release` inferred as today's blocklist rule, `salvage: none`); holds without `deadline_in_s` get `held (stale)` after 24 h; the v1 adapter imports from the delivery record; `accepted` rows are ignored |
| new | old | `pp_status`/`final_dir` are still on the event; `/request-admissions` still answers; `accept` answers `200` no-op so old curator's ack settles. **Known gap for this window:** new runner fails what old curator still parks (audit C1/C4) — every PP failure in the window is a one-way park, so the curator milestone deploys the same day (plan §5) |
| new | new | the contract |

| Curator | Cinema | Works because |
|---|---|---|
| new | old | `wait_ms`, `request_key` and `probe_paths` are ignored by old cinema; 202 is handled; the status poll gets 403 and the sub-delivery shows `queued (cinema does not report results)`; the Test falls back to the legacy probe (§4.3); old cinema's 422 with a roots list settles the delivery as skipped |
| old | new | nothing changes for old curator |
| new (0.48.0+) | without `removed_paths` | a move sends the new folder only and says the old entry stays until cinema's next scan (§4.4) |

Order: runner M1 → curator M2 (same day) → runner M3 → curator M4 → curator
M5 + cinema M5 → M6 deletions (see the plan). Nothing is feature-gated in
code; where an enable is needed it is advisory in the Developer tab.

---

## 7. Non-goals

- **No new transport.** SSE + REST + SQLite, as today. No broker, no gRPC.
- **No curator → runner cleanup commands.** Curator never deletes under
  `/processing`; runner never deletes under `<completed>`.
- **No title matching across any seam.** Transfer token and ids only.
- **No per-symptom watchdogs.** A stuck state is fixed by giving it a
  deadline in the state machine, not by a sweeper that looks for it.
- **No new caps.** The two that remain (bytes budget, 20/12 h) are the only
  two.
- **No curator-authored final terminals.** Curator may give up waiting; only
  runner may say what happened.
- **No mark-bad API** in this round (§5.4).
- **No backlog mutation** by the rewrite. The 1.99 TB on nuc3 is handled by
  the plan's M7 as a read-only report and operator-approved batches under the
  same per-file evidence rule as §3.4.

## Explicit cleanup of cancelled empty import stages

`POST /queue/{id}/import-review` supports `preview_stage_cleanup` and
`cleanup_stages` for exact placement `stage:<id>` selections. Both require the
current `generationKey`, decimal-string `epoch` and `ids`. Preview returns
`stages: [{id, stage, fingerprint, absent}]`. Cleanup additionally requires
`fingerprints` keyed by the selected stage IDs and `acknowledged: true`.

Only a durably cancelled attempt with no writer, pending/retained publication
custody, title owner or storage decision conflict is eligible. The original
placement must identify its mounted storage, parent and temporary object.
Only the original `.monarr-stage-<placement-id>` regular **zero-byte** file
may leave; nonempty, replaced, symlinked or unidentifiable stages stay held.
An existing prior-file backup prevents disposal. Library targets and backups
are never unlinked by this action. Every file generation is checked again
through a retained descriptor immediately before the descriptor-relative unlink.
Physical disposal precedes the custody acknowledgement. After a crash, a fresh
verified absent-stage preview can settle the still-held ledger. Existing
`operator_disposed` remains an external-disposition attestation, without I/O.

An open `runner_done_to_import` timing is not live waiting work when its exact
transfer is durably failed, payload removed, salvage absent and all stage and
publication custody settled. The open audit row remains, and no successful
latency is invented. Closed successful samples and legacy delivery audit
receipts are unchanged.

## 8. Shared disk I/O view (advisory)

[ADR 0032](adr/0032-storage-io-and-after-watching.md). Curator owns the device
map and serves `GET /api/v1/system/io` (owner or API key). Field names are
snake_case; this is the shape a peer serves too:

```json
{
  "app": "curator",
  "generated_at": "2026-12-08T16:21:00Z",
  "devices": [{
    "device_id": "qnap-20t", "label": "20T", "kind": "usb",
    "state": "saturated", "latency_ms": 310, "read_bps": 0, "write_bps": 6291456,
    "free_bytes": 230854492160, "total_bytes": 19791209299968,
    "stores": [{ "name": "20T", "path": "/20t", "state": "saturated", "root_id": 1 }]
  }],
  "claims": [{
    "app": "curator", "device_id": "qnap-20t", "class": "import", "kind": "import",
    "title": "Quem Ama Cuida S01E162", "bytes_est": 8268055552,
    "started": "2026-12-08T16:20:41Z", "ttl": 60
  }]
}
```

- `state`: `ok | strained | saturated | unknown`. NFS latency per operation,
  strained above 50 ms (back below 30), saturated above 250 ms (back below
  150), three samples to change, `ok` after 60 s idle.
- `class`: `playback > import > offload > scan`. A claim lives while its work
  runs; a reader drops one older than `ttl` seconds.
- A store's `name` is a display label, unique within one report but not
  stable: adding a store that shares its folder name lengthens it
  (`movies` becomes `disk1/movies`). Key on `root_id` or `path`, never `name`.
- A peer claim is placed on a Curator device by `device_id`, else by the
  peer device's store paths. An undeclared NFS store's `device_id` is its
  export as mounted (`nas:/20T`), so a peer that reports the export matches
  directly. `started` and `generated_at` are RFC 3339 times.
- `?include=peers` adds `peers: [{name, state: ok|unknown, fetched_at, error,
  devices, claims}]`, each claim with the `curator_device_id` it was placed on.
  Curator reads each enabled Cinema notifier's `/api/v1/system/io` every 30 s;
  older than 60 s is `unknown`.
- **Advisory only.** The one behaviour: Curator's offloads and after-watching
  runs wait while an `import` or `playback` claim is live on the same device.
  Missing peer data never blocks anything; nothing on the playback or
  download path reads this.
