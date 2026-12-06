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
- [x] Task W — web: registries, shell at three widths, item page, tables and settings in the Marquee language, 8 display tests and 70 contrast cases. Rendered in Chrome at 1440, 1000 and 390 px, dark and light.
- [x] Task M — mobile: registries, tokens, floating tab pill, tablet rail, status badges on Activity, stepper on item status. Typecheck and 213 tests pass. Not run on a device or simulator.
- [x] Integration, `VERSION` 0.56.0, static renderings under `docs/renderings/marquee/`.
- [ ] Adversarial review and corrections.
- [ ] Final gates, merge, cleanup.

## Decisions

- 2026-12-06 — Name `Marquee`, id `marquee`, chosen by the coordinator while
  the owner was mid-conversation; no collision in any of the three
  repositories. Rename is one constant per client if he prefers another.
- 2026-12-06 — Marquee's accents differ from the brand crimson on purpose
  (contract §2). The existing `noirr` palette is untouched.
- 2026-12-06 — The destination list keeps its current order in the Marquee
  sidebar; Activity and Settings are not moved to the bottom, because the
  contract forbids changing the list.
- 2026-12-06 — Marquee's bottom bar starts at 840 px (`usePhoneShell`); every
  other layout keeps 768 px.
- 2026-12-06 — Status pills under Marquee are outlined with no colour wash:
  the app's 18% wash put status text under 4.5:1 in light mode (ok on surface
  measured 4.20:1). On mobile the selected-chip tint drops from 14% to 8% in
  Marquee light for the same reason (4.26:1 before, 4.63:1 after). No contract
  colour changed.
- 2026-12-06 — Mobile maps the server's `waiting` item state to Stalled; the
  six-word vocabulary has no word for "blocked on something outside Curator".

## What differs from the rendering

- The current-step card and the match card are stacked, not side by side:
  the stepper lives inside the status panel and placing them side by side
  needs markup the plan's non-goals rule out.
- There is no history table, because the item page has no history data. The
  earlier attempts are drawn as that table.
- Built from the contract with no rendering: the web shell at all three
  widths, library, System and Settings; every mobile screen.

## Execution log

| Date | Task | Model · session | What happened |
|---|---|---|---|
| 2026-12-06 | Plan | Fable 5.2 · `session_01BCWLA32TDVMe4wRbGphidM` | Reference, contract and this plan written; tasks W and M dispatched |
| 2026-12-06 | W | Opus 5.5 · same session | `6388f59` · `83d9c6e` · `181262c`; typecheck clean, 271 web tests pass, browser-rendered |
| 2026-12-06 | M | Opus 5.5 · same session | `00ae9d3` · `b180a43` · `379627f`; typecheck clean, 213 mobile tests pass, no device run |
| 2026-12-06 | Integration | Fable 5.2 · same session | Both tasks merged into `claude/marquee`; `VERSION` 0.56.0 |
