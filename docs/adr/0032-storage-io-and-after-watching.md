# ADR 0032 — Storage operations, per-device limits and after-watching retention

**Status:** accepted (curator 0.59.0) · **Date:** 2026-12-08 ·
**Contract:** [shared disk I/O view](../PIPELINE_CONTRACT.md#8-shared-disk-io-view-advisory) ·
**Amended by:** [ADR 0033](0033-binge-plans.md) (proposed): §4 gains a member
set keyed by Cinema user id, and skips a binge plan's files.

**Read with:** [ADR 0028](0028-offload.md) (offload, which this starts
automatically) · [ADR 0027](0027-rematch-file-moves.md) (moves, listed here) ·
[ADR 0020](0020-one-folder-one-item.md) (one folder per title: unchanged).

## Context

The 20T store is one USB disk, 99% full and 100% busy. Four import workers,
the HDR10+ scans Cinema runs, playback and any offload all hit it at once, and
nothing in Curator could see that, say it, or hold its own work back. Space
was freed only by hand, one Offload at a time, and nothing showed what storage
work was running, waiting or done.

## Decision

1. **Storage is a view in Activity, beside the job views.** It lists, from
   the durable operations and the in-flight registry only (no new state):
   offloads, after-watching runs, imports writing to or waiting on a store,
   re-match moves and source cleanups, each with progress, its store and a
   link to the title. A per-store capacity card heads it. A title page shows
   the same rows for that title as *Storage activity*, with Re-acquire on a
   finished offload.
2. **Each store has a device, a free-space floor and an import limit.** The
   device is the store's NFS export (`nas:/20T`, as every app mounting it
   names it), else its filesystem (`fs:<st_dev>`), unless the owner declares
   one, which joins stores that share a disk across filesystems. The floor
   defaults to the smaller of 100 GB and 2% of the store; the limit to 1 for a
   USB disk, 2 for a disk and the worker count otherwise. All three live on
   `root_folders` (migration `0096`); blank means automatic.
3. **Admission happens at dequeue, not enqueue.** A manual import or retry
   treats a refused enqueue as a failed import, so the floor and the device
   slot are checked when a worker takes the job. A job that would leave its
   store below the floor is parked and offered again after each store-map
   refresh (15 s); a job over its device's limit waits for that device's next
   free slot. A device whose NFS latency is saturated takes one import at a
   time. The queue row says why it waits (`importWait`).
4. **After watching is a per-show rule that starts ordinary offloads.**
   "Keep the last N watched episodes | seasons", over `plurx_watched`:
   - episode mode offloads watched episodes older than the last N in air
     order; a multi-episode file goes only when every episode on it
     qualifies;
   - season mode: a season is finished when every regular episode is watched;
     keep the last N finished seasons and the season in progress, offload
     older finished seasons with season scope;
   - never an unwatched episode, never season 0, never a watch older than the
     file it would delete (a re-acquired episode has to be watched again);
   - whose watching counts: anyone, everyone (every account seen watching
     this show) or chosen people; plus a wait in days after watching;
   - a dry run before saving, and saving needs an explicit acknowledgement
     that offloading deletes files.
   An hourly task evaluates every rule and starts each target through
   `StartOffload` with the preview fingerprint, as a person's Offload would
   (this extends ADR 0028, which only ever started on request). A Cinema that
   would drop watch history stops the run for review instead.
5. **A shared, advisory disk I/O view.** Curator owns the device map and
   publishes `GET /api/v1/system/io`: devices, Curator's live claims
   (`playback | import | offload | scan`, 60 s TTL) and NFS latency from
   `/proc/self/mountstats` reduced to ok / strained / saturated with
   hysteresis. It reads the same report from each configured Cinema every
   30 s; a peer older than 60 s is unknown and never blocks. The one
   behaviour it drives: **an offload or after-watching run waits while an
   import or a playback is live on the same device.** Nothing waits on a
   scan, nothing touches the playback or download path, and there is no new
   service.

## Consequences

- One busy USB disk takes one import at a time and stops filling at its
  floor; the other stores keep importing.
- Space is freed by rule, visibly, and every freed episode is a normal
  offloaded row Re-acquire brings back.
- The view is advisory: a peer that is down, old or absent changes nothing.
- Runner is not a peer of this view. It writes to its own processing volume,
  and Curator's import, which claims the library disk, does the rest: of the
  183 Runner publications recorded from October 3 to December 22, 2026 (UTC),
  176 landed on the processing volume, 7 on the NAS `working` export and none
  on a library store. Build Runner's half (its own `system/io` report, with
  claims of class `import`) only if a Runner category is ever pointed at a
  library store.
- Per-season placement across stores needs an ADR amending ADR 0020 and is
  not part of this decision.
