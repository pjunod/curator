# Marquee in Curator — plan, progress and decisions

**Status:** merged to `main` on 2026-12-06 as `13a93d2`
([PR #227](https://github.com/pjunod/curator/pull/227)); deployment is the
owner's · **Executes:** [MARQUEE_DESIGN_CONTRACT.md](MARQUEE_DESIGN_CONTRACT.md)
· **Written:** 2026-12-06 · **Baseline:** `e11e2a1` · **Owner:** Claude (Fable
5.2 coordinating; Opus 5.5 sub-sessions building)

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
- [x] Adversarial review (Fable 5.2, verified against `3a18f57`): one must-fix, five should-fix; listed under Review findings.
- [x] Review corrections: all six findings and five nits fixed and merged into `claude/marquee`.
- [x] Final gates: all 19 required checks passed on `8af84fc`, including the end-to-end job that runs the new `marquee-shell.spec.ts`. Merged as `13a93d2`; task branches and worktrees removed.
- [ ] Tried by the owner. Not yet run on a phone or tablet by anyone.

## Review corrections

- The Marquee web shell no longer swaps React shells at 768–839 px. Like
  Theater it restyles the one shell in CSS, with a bottom bar carrying every
  destination, so switching layouts keeps the page mounted at every width:
  typed input, scroll, focus and the open Display picker survive.
  `web/src/router.tsx` and `web/src/useIsMobile.ts` are back to `main` byte
  for byte.
- Under 840 px Marquee controls are at least 44 px and wide tables scroll
  inside their card; the icon rail fits the viewport at every scroll
  position.
- Info pills use the contract's `info` colour; the Marquee palette sets its
  own calendar washes; mobile's outlined badge follows the Marquee palette
  under any layout; the mobile stepper's current step is a fill inside a
  visible ring.
- Verified: web 303 and mobile 229 unit tests pass; the new
  `test/e2e/tests/marquee-shell.spec.ts` fails on `3a18f57` (3 of 5) and
  passes on the fix (5 of 5); Classic, Plex and Theater are byte-identical to
  `3a18f57` on Library, an item page and Settings at 1440, 1000, 800 and
  390 px. Not proven to fail without its fix: the 768–839 table rules (the
  fixture's tables fit at 800 px).

## Decisions

- 2026-12-06 — Name `Marquee`, id `marquee`, chosen by the coordinator while
  the owner was mid-conversation; no collision in any of the three
  repositories. Rename is one constant per client if he prefers another.
- 2026-12-06 — Marquee's accents differ from the brand crimson on purpose
  (contract §2). The existing `noirr` palette is untouched.
- 2026-12-06 — The destination list keeps its current order in the Marquee
  sidebar; Activity and Settings are not moved to the bottom, because the
  contract forbids changing the list.
- 2026-12-06 — From 768 to 839 px the Marquee bottom bar shows all eleven
  destinations in order; below 768 px it is the app's four tabs and More.
  Chosen so the shell never remounts. Worth the owner's look.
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
- On tablets the mobile app uses the existing rail for every screen 720 pt
  and wider, not the contract's top tab pill that converts to a sidebar; the
  app has no such container and adding one is a new navigation stack.

## Review findings

Fable 5.2, adversarial, against `3a18f57`. The reviewer ran both test
suites, compared 216 screenshot pairs of base against head across nine pages,
six display combinations and four widths, and compared the built CSS rule by
rule: with Marquee never selected, nothing differs.

1. **Must fix — switching to or from Marquee between 768 and 839 px remounted
   the page.** The shell hook swapped the root element, so typed form input,
   scroll position and focus were lost. `web/src/router.tsx`,
   `web/src/useIsMobile.ts`.
2. Marquee lowered phone buttons from 40 to 36 px (`web/src/marquee.css`).
3. Marquee's phone shell at 768–839 px lacked the phone table rules; System
   side-scrolled by 4 px at 800 px.
4. No test covered the shell hook or the Marquee shell.
5. Mobile's badge contrast fix was keyed to the layout, not the palette;
   Marquee light under another layout measured 4.49:1 and 4.46:1.
6. Web info pills used the accent colour, not the contract's `info`.

Nits: a contrast test titled "every palette" that looped over four; the
stepper's ring rendering as a solid disc; the rail's height on short windows;
missing `--ok-soft` and `--error-soft`; no exact-value assertion on web.

## Execution log

| Date | Task | Model · session | What happened |
|---|---|---|---|
| 2026-12-06 | Plan | Fable 5.2 · `session_01BCWLA32TDVMe4wRbGphidM` | Reference, contract and this plan written; tasks W and M dispatched |
| 2026-12-06 | W | Opus 5.5 · same session | `6388f59` · `83d9c6e` · `181262c`; typecheck clean, 271 web tests pass, browser-rendered |
| 2026-12-06 | M | Opus 5.5 · same session | `00ae9d3` · `b180a43` · `379627f`; typecheck clean, 213 mobile tests pass, no device run |
| 2026-12-06 | Integration | Fable 5.2 · same session | Both tasks merged into `claude/marquee`; `VERSION` 0.56.0 |
| 2026-12-06 | Review | Fable 5.2 · same session | Adversarial review against `3a18f57`: 1 must-fix, 5 should-fix, 5 nits |
| 2026-12-06 | Merge | Fable 5.2 · same session | Required checks green on `8af84fc`; merged as `13a93d2` |
| 2026-12-06 | Fixes | Opus 5.5 · same session | `b65c987` · `33d1d37` · `2bb045d` · `1fd2db3` · `a8dc717` · `42e2757`; merged into `claude/marquee` |
