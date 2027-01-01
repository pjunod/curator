# ADR 0024 — saturated episode outcomes and season acquisition

**Status:** proposed · **Date:** 2026-10-01

Companion to [the implementation contract](../plan-season-acquisition.md).

## Decision

Compare complete season/copy discovery before automatic dispatch. Maximize
attainable eligible outcomes per episode, saturating each at the profile target.
Evaluate no pack and every uniform full-season pack with independently useful
singles. Among equivalent outcomes minimize known-zero torrent risk, unpriced
transfers, known bytes, unknown torrent health, redundant payload and transfers.
Source/format preferences only break final ties.

Protect existing files and selected better-single slots with immutable import
allowlists. Measured live policy precedes publication. Persist one execution
plan and existing download intents; uncertainty is a reservation, not rejection.
Bound broad claims while retaining affected episode custody. Use a shared
request ledger and checkpointed queue to finish feasible discovery comparisons.

## Consequences

The optimizer cannot trade one episode's quality against another's. Mixed or
partial pack payload shapes are excluded. Full pack bytes are charged even when
protected files are skipped. Singles during genuine incomplete discovery can
later duplicate pack bytes; that availability tradeoff is explicit. Seven-day
uncertainty retry accepts possible duplicates and records a persistent warning.
One acquisition/import process remains required; deployment is excluded.

## Failed discovery recovery — 2026-11-13

Optimistic snapshot/custody races are scheduling deferrals: clear discovery
evidence and compare again after 30 seconds without exhausting the failure
budget. The admission transaction still checks the library revision.

The season coordinator also recovers exhausted searches when an aired,
monitored episode remains missing and unreserved. It retries after five
minutes, doubling to a one-hour ceiling on repeated failures. Every recovery
uses a fresh background checkpoint; an atomic check against the newest job
prevents superseding a concurrent request. Completed comparisons, provider
budgets, offloads, monitoring and re-grab caps retain their existing rules.

Receipts can precede history and omit fetched counts. The Runner adapter
supplements failed receipts from one bounded recent history page, requiring
both the job ID and transfer token. History supplies only measurements; the
receipt retains outcome and blame authority. Unavailable measurements retain
the conservative full-release bandwidth charge.

## Addendum — one slow indexer does not hold a comparison; open searches are visible (0.58.3, 2026-12-08)

**Back-off degrades a scope.** A season comparison used to wait until every
indexer had answered. An indexer that asked to slow down (429, `RetryAt`,
its stored retry delay) therefore held the decision until it recovered, and
because a started comparison holds the one admission slot, every other
season search queued behind it. Now, once every scope still open is waiting
more than two minutes on a provider back-off and another indexer (not one
of those waiting: excluding a scope drops its indexer's evidence) has
answered the season query in full, those scopes are excluded as degraded
(reason "provider back-off until …; decided without it", keeping their
`RetryAt`) and the comparison decides on what came back. Failures and auth
errors already degraded a scope; this only adds back-off. While no indexer has
answered, or the wait is under two minutes, it still waits.

An indexer whose request allowance (this install's own daily budget) runs
out mid-comparison is excluded the same way, by the owner's decision on
2026-12-08: admission already avoids opening work the allowance cannot
finish, so running out mid-way is an interruption, and the upgrade path
covers a worse pick. Its reason reads "request allowance used up until …".

**Follow-up.** A comparison that decided without an indexer ends its epoch
as incomplete, as before, but wakes when the excluded indexer can next be
asked (clamped to one hour to a day) instead of a flat day. The follow-up
re-reads what is wanted: if every target met the profile, it has nothing to
do; otherwise the late indexer's releases compete through the normal
upgrade path. Accepted cost: an episode grabbed below target may be
downloaded twice, and singles grabbed now can be duplicated by a pack found
later (as for any incomplete discovery).

**Open searches are a read-only projection.** The item page and Activity →
Searches read queued and leased `acquisition.season` jobs: the payload
checkpoint (`started`, `scopes`, `releases`, `manual`, `trigger`) and the
deferral reason the queue stores on the row. Reasons map to stable codes
(`provider_backoff`, `allowance_spent`, `behind_comparison`, `capacity`,
`download_queue`, `active_downloads`, `indexer_retry`, `library_changed`, `restarting`,
`regrab`, `promoted`, `next_epoch`); a test fails if a deferral reason in the
code has no code. These payload fields and codes are now a contract. The
admission rule is unchanged: a started comparison holds the slot; a manual
one waits only behind open manual ones, an automatic one behind any.

## Addendum — a waiting comparison lets the admission slot go (0.59.4, 2026-12-08)

**Why.** The 0.58.3 addendum lets a comparison decide without an indexer
that is backing off, but only once another indexer has answered. When every
indexer is backing off, or none has answered yet, the comparison still
waits, and because a started comparison held the single admission slot while
it waited, every other season search queued behind it for hours (field
report 2026-12-08: The Gilded Age S4 waited on a backed-off indexer with
about 36 season searches behind it). The slot exists so that one season's
discovery runs at a time, not so that a comparison can reserve the queue
while it is not running.

**Release.** A started comparison lets the slot go (`slotReleased` in its
checkpoint) once it has waited without progress for more than five minutes:
either one step ends deferred more than five minutes ahead, or several
shorter waits in a row add up to it (`waitingSince` is set at the first wait
after progress, where progress is starting, another page asked, a scope
finished or releases found; failures and retry times are not progress). Its
evidence (`started`, `deadline`, `revision`, `scopes`, `releases`) is kept as
it was. A single short wait (an indexer retry, the two-minute stall grace)
keeps the slot, so a comparison about to go on is not overtaken. Settling
the slot never changes a step's outcome: if the write fails it is logged and
settled again after the next step.

**Claim.** Taking the slot, on first admission and on resume, is one
conditional write of the checkpoint: it succeeds only if no other comparison
keeps this one out, so workers that find the slot free at the same moment
cannot both take it. The count read before first admission is advisory, to
skip the capacity reads when the slot is plainly taken.

**Resume.** When a released comparison runs again it first claims the slot.
If it is kept out (same allowance rule: a manual one waits only behind
manual holders), it sets `slotWaiting`, defers a minute with "waiting for
admitted season comparison" and keeps its checkpoint. A comparison that is
`slotWaiting` keeps every comparison not yet started out of the slot, and
later waiting ones (by job id), so the holder finishing hands the slot to
the oldest comparison ready to go on and a resumer cannot be overtaken until
its deadline. Any other outcome of its step clears `slotWaiting`. A holder
never yields to a resumer, so the two cannot livelock, and at most one
comparison per allowance class holds the slot at any time. The capacity
check that gated the first admission is not repeated: it was paid when the
comparison started, and its 24-hour deadline still applies (a resumer past
it refreshes as before). Every path that discards the evidence (refresh,
replan, a changed snapshot or revision) clears the slot fields too.

**Contract.** `slotReleased`, `slotWaiting` and `waitingSince` are checkpoint
fields, omitted when unset; checkpoints written before them read as holding
the slot. The admission rule in the 0.58.3 addendum now reads: a started
comparison holds the slot unless it has released it, and a released one
ready to go on waits ahead of comparisons not yet started.

## Addendum — the backlog pass compares every wanted season (0.68.0, 2026-12-31)

**Why.** The owner expects every run of the backlog search to search
everything wanted. Two rules prevented that: a cap of 20 searches per run over
a fixed order, and the seven-day cooldown after a completed comparison.

**Decision.** The backlog pass has no cap, and its requests are exempt from
the cooldown, as RSS improvements and failed grabs already were. The cooldown
still applies to other unattended requests and, at ten minutes, to a person
repeating their own. Request allowances are the only bound on a pass, and they
delay it rather than cut it short: seasons wait in the comparison queue, and
movies and books in one job of their own (`acquisition.backlog`) whose
progress is the search records, so a restart loses nothing. With a limited
indexer that job searches five titles per step, so neither queue takes the
whole allowance. "Run now" queues the same background work, not interactive
work.

Searches are ordered in three groups that take turns (watched in the last 30
days, missing, upgradable), longest-unsearched first in each. A search during
which an indexer's allowance was spent does not count as the title's full turn
(`search_records.deferred`). A back-off or a failure does: an indexer that is
down for good would otherwise leave every title owed one, and none ahead of
another. The seasons queued share one priority, because ranking missing above
upgradable would undo the turns.

**Parked comparisons.** A comparison that finished without some indexer is
parked up to a day. The next backlog pass is that next epoch and makes it due.

**Deep comparisons.** Searching one by one for episodes already on disk was
triggered by the previous comparison being a week old, which no longer
happens. `deepSince` in the checkpoint carries that clock from one comparison
to the next, so it stays weekly.

**Slot handover.** A comparison that ends a step for any reason other than the
slot makes the next waiter due a second later instead of leaving it to its
one-minute retry, and one that finds the slot free yields to a comparison that
has waited longer. A few hundred seasons would otherwise not drain between two
passes, nor in order.

**Evidence kept.** Queueing a comparison empties the payloads of the season's
finished ones; only the newest is ever read.
