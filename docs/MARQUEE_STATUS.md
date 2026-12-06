# Marquee in Curator — plan, progress and decisions

**Status:** building · **Executes:** [MARQUEE_DESIGN_CONTRACT.md](MARQUEE_DESIGN_CONTRACT.md)
· **Written:** 2026-12-06 · **Baseline:** `e11e2a1` · **Branch:**
`claude/marquee` · **Owner:** Claude (Fable 5.2 coordinating; Opus 5.5
sub-sessions building)

Companion to the [UI design reference](UI_DESIGN_REFERENCE.md) (the rules)
and the [design contract](MARQUEE_DESIGN_CONTRACT.md) (the design) — this is
*what Curator builds, who builds it, and where it stands*. Read the contract
first, then your task row. Standing instruction: if a step seems to need a
change to a default, an existing layout or palette, or any behaviour, stop
and record it under Decisions instead of improvising.

## 1. Objective

Add `Marquee` as a selectable layout and palette on the web app and the
mobile app, so the owner can try the 2026-12-06 renderings and switch back.
Nothing existing changes (contract §1 and §7).

## 2. Contract — the existing entry points

Re-verify each against the tree before editing; they were read at `e11e2a1`.

| Surface | Where the choice lives today | What Marquee adds |
|---|---|---|
| Web | `web/src/display.ts`: `LAYOUTS` (classic · plex · theater), `PALETTES`, keys `monarr-layout` · `monarr-palette` · `monarr-theme`; applied as `data-layout` · `data-palette` · `data-mode` on the root; styled in `web/src/styles.css` | `marquee` in both lists; `[data-layout='marquee']` structure and `[data-palette='marquee']` tokens for dark and light |
| Mobile | `mobile/src/preferences.ts`: `LayoutPreference`, `PalettePreference`, `LAYOUT_OPTIONS`, `PALETTE_OPTIONS`; provided through `mobile/src/preferences-context.tsx` | `marquee` in both unions and option lists, with tokens and layout treatment |

Curator's accent is teal (contract §2). The rendering for this repository is
`curator-item`: the item page with its pipeline stepper.

## 3. Tasks and file ownership

Two tasks run in parallel. They cannot collide because no file has two
owners.

| Task | Owns | Builds |
|---|---|---|
| W — web | `web/**`, the web parts of `docs/usage.md` and `docs/settings.md` | Layout and palette entries, the Marquee shell (sidebar, rail, bottom bar per contract §4), the item page per `curator-item`, tables and status badges per the reference §5, the contrast test |
| M — mobile | `mobile/**`, the mobile parts of `docs/usage.md` | Layout and palette entries, Marquee tokens, floating tab bar, status vocabulary on Activity and item status, the contrast test |
| Coordinator | `VERSION`, `docs/README.md`, this file, the two shared documents | Integration, version bump, review, gates, merge |

## 4. Non-goals

The contract's §7 applies in full. In this repository in particular: no
change to the Activity projection, the pipeline contract or any API call, and
no new settings tab.

## 5. Acceptance

Contract §8, proved here by:

```bash
make test-web     # web unit tests, including the new display and contrast cases
make test-e2e     # browser acceptance: existing flows unchanged with Marquee off
( cd mobile && npm run typecheck && npm test )
make lint
```

Per the repository rules these run once, after the adversarial review.

## Progress

- [x] Design reference and contract committed.
- [ ] Task W — web.
- [ ] Task M — mobile.
- [ ] Integration, `VERSION` bump, static renderings under `docs/renderings/marquee/`.
- [ ] Adversarial review and corrections.
- [ ] Final gates, merge, cleanup.

## Decisions

- 2026-12-06 — Name `Marquee`, id `marquee`, chosen by the coordinator while
  the owner was mid-conversation; no collision in any of the three
  repositories. Rename is one constant per client if he prefers another.
- 2026-12-06 — Marquee's accents differ from the brand crimson on purpose
  (contract §2). The existing `noirr` palette is untouched.

## Execution log

| Date | Task | Model · session | What happened |
|---|---|---|---|
| 2026-12-06 | Plan | Fable 5.2 · `session_01BCWLA32TDVMe4wRbGphidM` | Reference, contract and this plan written; tasks W and M dispatched |
