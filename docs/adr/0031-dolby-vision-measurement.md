# ADR 0031 — Dolby Vision and HDR attributes are measured, ranked by profile, and probed before grabbing

- **Status:** Accepted — design 2026-11-24; implementation tracked in effort
  E-F99485C2CA
- **Date:** 2026-11-24
- **Relates to:** ADR [0013](0013-measured-quality.md) (measured quality and
  the native probe this extends), ADR [0014](0014-target-profiles.md) (the
  profile model that gains an HDR order), ADR [0022](0022-audio-language.md)
  (the precedent for a profile axis that is not a resolution rank), ADR
  [0019](0019-release-identity-evidence.md) (release names are evidence, not
  facts)

## Context

Curator records whether a file carries Dolby Vision and nothing else about
it. The native walkers see the `dvcC`/`dvvC` box in MP4
([mp4.go](../../internal/domain/mediainfo/mp4.go)) and the matching
`BlockAddIDType` in Matroska
([ebml.go](../../internal/domain/mediainfo/ebml.go)) and append `"dv"` to
`VideoInfo.HDR`. The ffprobe mapping
([probe.go](../../internal/infra/probe/probe.go)) does not even do that: it
reads only the colour transfer, so an MKV probed through ffprobe has no DV
at all. The release parser has no HDR vocabulary, so a search cannot tell
`DV`, `DoVi`, `HDR10+` or `DV.HDR10` releases apart from SDR ones.

That is too little for what Dolby Vision actually varies on:

| Attribute | Where it lives | Why it matters |
|---|---|---|
| Profile (5, 7, 8, 10, …) | config record byte 2 | P5 has no HDR10 base layer and plays wrong anywhere DV is not decoded; P7 is the disc format; P8 is the single-layer streaming/encode format |
| Level | config record | Resolution/frame-rate envelope |
| `rpu`/`el`/`bl` present flags | config record | Whether a second (enhancement) layer exists |
| BL signal compatibility id | config record | 1 = HDR10, 2 = SDR, 4 = HLG, 6 = HDR10 (Blu-ray); says what a non-DV player shows |
| EL type: none / MEL / FEL | first RPU (NLQ parameters) | A Full Enhancement Layer carries real residual picture data; a Minimal one carries none and looks identical to P8.1 |
| CM version (2.9 / 4.0) | first RPU (extension blocks) | CM v4.0 trims map better on modern displays |
| HDR10+ | ST 2094-40 SEI (HEVC) / ITU-T T.35 in MKV BlockAdditions | Dynamic metadata without DV |

The two most valuable facts, FEL versus MEL and whether a "DV" release is
P5, are not in any release name reliably. The P7 FEL/MEL split is not in the
config record at all. Only the bytes settle it, and before a grab Curator
has no bytes.

## Decision

### 1. `VideoInfo` gains a measured Dolby Vision record and HDR10+

```
VideoInfo {
    …
    HDR    []string        // unchanged; "hdr10plus" added to the vocabulary
    DoVi   *DoViInfo       // nil = no DV config record found
}
DoViInfo {
    Profile       int     // 5, 7, 8, …
    Level         int
    RPU, EL, BL   bool    // presence flags from the config record
    BLCompatID    int     // 0 none, 1 HDR10, 2 SDR, 4 HLG, 6 HDR10 (UHD-BD)
    ELType        string  // "" unknown, "none", "mel", "fel"
    CMVersion     string  // "" unknown, "2.9", "4.0"
    Source        string  // "config" | "rpu" — how far the probe got
}
```

`ELType` and `CMVersion` come from the first RPU. A probe that reached the
config record but not an RPU leaves them empty, which means *unknown*, not
*absent* — the ADR 0013 §5 rule on a new axis. `ELType = "none"` is set
from the config record alone when `EL` is false (single-layer P5/P8).

### 2. One decoder, used by every probe path

A pure `internal/domain/mediainfo/dovi` package decodes:

- the `dvcC`/`dvvC`/`dvwC` configuration record (MP4 sample entry box and
  Matroska `BlockAddIDExtraData` carry the same 24 bytes);
- the first RPU NAL unit (HEVC NAL type 62 in-band for P5/P8; the EL
  track's or interleaved NAL for P7 MKV), unescaping emulation prevention
  bytes, enough to read the NLQ method and whether residual mapping is
  non-trivial (FEL) or identity (MEL), and the CM version from the
  extension metadata blocks;
- the HDR10+ presence marker (ST 2094-40 user data, country code 0xB5,
  provider 0x003C, oriented code 0x0001).

The native EBML and MP4 walkers hand it the config record and, when the
byte budget reaches the first video frame, the first access unit. The
ffprobe path maps `side_data_list` entries (`DOVI configuration record`,
`Dolby Vision RPU Data`, `HDR Dynamic Metadata SMPTE2094-40`) onto the same
struct, so a file never gets a different answer depending on which prober
read it. The decoder gets the parser treatment: committed truncated
corpus, fuzz target, never panics. The probe byte budget rises only as far
as needed to reach the first frame (single-digit MiB, as ADR 0013 already
allows).

### 3. Release names carry HDR claims with a confidence

The parser gains an `HDR` claim on `Parsed`:

```
HDRClaim {
    Formats    []string // "dv", "hdr10", "hdr10plus", "hlg"
    DVProfile  int      // 0 unknown; 5, 7, 8
    ELType     string   // "", "mel", "fel"
    Confidence string   // "high" | "medium" | "low"
}
```

Tokens: `DV`, `DoVi`, `DOLBY.VISION`, `HDR`, `HDR10`, `HDR10+`, `HDR10P`,
`HDR10PLUS`, `HLG`, explicit `P5`/`P7`/`P8`/`FEL`/`MEL`, and the hybrid
`DV.HDR10`/`DV HDR10+`. Explicit profile tags give high confidence. An
inferred profile is medium or low: a UHD BluRay REMUX with DV is likely P7
(medium), a WEB-DL with DV and no HDR tag is likely P5 (medium), an encode
with `DV.HDR10` is likely P8.1 (medium), a bare `DV` with nothing else is
low. The claim never says FEL unless the name says it. These are the
dashed "DV P7?" badges in the UI; measured values are the solid ones.

### 4. Profiles order and reject HDR tiers, measured outranks claimed

A profile gains an optional HDR order, following the ADR 0022 pattern of a
criterion beside the resolution target rather than a new resolution tier:

```
Profile {
    …
    HDROrder  []string  // e.g. ["dv-p7-fel","dv-p7-mel","dv-p8","hdr10plus","hdr10"]
    HDRReject []string  // e.g. ["dv-p5","sdr-2160"]
}
```

Empty means no opinion, which is every existing profile. The tier of a file
or release is computed from its measured `DoViInfo`/`HDR`, else its name
claim. Within the ADR 0014 predicates the HDR tier breaks ties after
resolution and source and before custom-format score. A rejected tier is
refused with `hdr_rejected`. A measured tier always outranks a claimed tier
of the same rank, and an unknown tier (probe failed, name silent) never
ranks above a measured one.

**Amendment (2026-12-13): leaving SDR outranks source.** When the on-disk
file is measured SDR and the profile has an HDR order, a release at the same
resolution whose *measured* tier the order ranks above SDR is an upgrade
regardless of source, provided the profile accepts it (target cap, floor,
language, refusals). A name claim, however outright, only makes such a
release `Measurable` for the pre-flight probe; the probe decides. Between
HDR tiers source still precedes the HDR tier, and resolution is never
traded. Going from no HDR to HDR changes the picture; Remux against an
encode is a bitrate difference. Its mirror keeps the two from cycling: a
release surely SDR (measured or stated) never replaces a file whose tier the
order ranks above SDR, however much better its source, so a file that left
SDR is not taken back for the Remux it replaced. Pre-flight probes a release
whose name is sure whenever the decision is `Measurable`. Prompted by a Game of Thrones season search that refused every
Dolby Vision release over an SDR file with "DV P8 does not improve on SDR",
which also exposed two defects fixed with it: refusals blamed the HDR order
for resolution or source downgrades it never judged, and an equal-quality
HDR release was never probed while the quality target was unmet. §5's
derivation likewise ties SDR with every tier a device shows only as SDR.

The `met` rule follows ADR 0013 §5: an on-disk file whose HDR tier is
unknown counts as met on that axis. A file is an upgrade target on the HDR
axis only when its measured tier is below the profile's top tier and
upgrades are on.

### 5. The order can be derived from the playback device

Cinema (plurx) knows what each player decodes: whether it decodes a P7 EL,
whether it plays P5, and whether it renders HDR10+ or falls back to static
metadata. Curator reads that capability report and offers "derive order
from device": tiers a device renders identically collapse (on a device that
drops the EL, P7 FEL, P7 MEL and P8 are one tier), and tiers it cannot play
correctly are proposed as rejections. The derivation fills the profile's
fields; the profile, not the device, remains the policy.

### 6. Pre-flight probe: Runner fetches bytes, Curator interprets them

Before grabbing, Curator asks Runner for the head of the top N candidates:

```
POST /api/v1/probe   {"nzb": <nzb or id>, "bytes": 4194304}
→ {"status":"ok", "file", "file_size", "path":["yenc","rar-store"],
   "articles", "bytes", "body": "/api/v1/probe/<id>/head"}
→ {"status":"unavailable", "reason":"encrypted"|"compressed"|"missing_articles"|…}
```

Runner picks the main inner file (largest, by par2 or RAR headers when
names are obfuscated), fetches and yEnc-decodes only the articles covering
the first N bytes, and unwraps store-mode RAR. It never parses video. A
compressed or encrypted archive, or missing articles, returns a reason.

Curator passes the returned bytes to the same `mediainfo.Probe` it runs on
imported files, so a pre-flight measurement and a post-import measurement
cannot disagree. Search results show both the name claim and the
measurement; ranking uses the measurement when present. The measured
`ELType` is stored per title (`FEL on disc`), so later remux searches for
that title expect FEL and flag a MEL remux as a different master.

Probing is ordinary profile configuration (how many top candidates, bytes
per probe, what to do when a probe cannot read), not a feature gate. With
no Runner reachable the search behaves exactly as today, ranking by name
claims.

### 7. Cinema shows the measurement and the outcome

Cinema reads the measured `DoViInfo` per version through Curator's existing
file metadata, shows it on each version, says how each registered device
will play it (full FEL, DV tone-mapped, EL dropped, HDR10 base layer), and
the player overlay says "EL dropped" when that happens rather than hiding
it.

### 8. Built: measurement (v0.39.0)

What the first slice settled while building §1–§2:

- **The Matroska DV signal was being read in the wrong element.**
  `BlockAdditionMapping` is a child of `TrackEntry`; the walker looked for
  it inside `Video`, and the hand-built test fixture made the same mistake,
  so real mkvmerge output was recognised only when its CodecID happened to
  say Dolby Vision. It is now read where the spec puts it, with its
  `BlockAddIDExtraData` (the configuration record).
- **The RPU parser is a port of libdovi's** (`dolby_vision` crate, MIT), the
  de facto reference, and it checks the RPU's CRC32 before trusting a field.
  Its tests run against RPUs libdovi wrote, with libdovi's own parse as the
  expectation; MEL and CM v2.9, which those fixtures lack, are covered by an
  RPU written from the syntax table.
- **The first frame is read without reading the frame.** Both walkers step
  over NAL units by their length prefixes and read only the RPU (type 62) and
  prefix SEI (type 39) bodies, so a multi-MiB UHD keyframe costs a few KiB of
  budget. MP4 finds the first sample from `stsz`/`stco`/`co64`, or, in a
  fragmented file, from the first `moof`'s `tfhd`/`trun`.
- **HDR10+ implies HDR10.** ST 2094-40 is defined over a PQ signal, so the SEI
  proves the HDR10 base even when an MP4 carries no `colr` box.
- **The ffprobe path is one call**, adding `-show_frames -read_intervals
  %+#1` to read the first frame's side data, and maps FFmpeg's decoded RPU
  fields onto `dovi.Header` and `dovi.NLQ`, so profile and FEL/MEL go through
  the same functions. FFmpeg does not print the CM version or level 6, so
  those stay unknown on that path. A test holds the two paths equal on every
  field FFmpeg reports, using committed ffprobe output for the same fixtures.
- **Existing measurements are refreshed by revision, not by migration.**
  `Info` records the `ProberRevision` that measured it; `Info.Outdated()`
  says whether the current prober would learn more (revision 2: HEVC
  files), and the scan's `NeedsProbe` queues those like any unprobed file
  (ADR 0013 §4). A manual quality is kept; its HDR facts are measured (§13).

### 9. Built: ranking and pre-flight (v0.39.0)

- **One tier vocabulary** (`internal/domain/hdr`) serves name claims,
  measurements and profiles: `dv-p7-fel`, `dv-p7-mel`, `dv-p8`,
  `dv-p10`, `hdr10plus`, `hdr10`, `hlg`, `dv-p5`, `dv-p10-0`, `sdr`, plus the partly-known
  `dv-p7` (EL not read), `dv-p10-any` (base not known) and `dv` (profile not known). A partly-known tier
  on a release being judged ranks as the worst tier it could be; on a file
  already on disk it counts as the best it could be, so a file known only as
  "Dolby Vision" (no configuration record or RPU decoded, or measured before
  prober revision 2) is never replaced by HDR10 on the chance that it is
  profile 5 (the don't-churn rule of ADR 0013 §5).
- **Only sure evidence refuses.** A measurement, or a name stating the
  profile outright, can put a release on the profile's refusal list; an
  inferred profile ("DV on a web release is probably P5") only ranks. The
  pre-flight probe is what turns the guess into a refusal. The same holds
  for upgrades: an HDR-only upgrade over a file on disk needs sure evidence
  about the release, so an inferred "REMUX DV is probably P7" never replaces
  a measured 8.1 file until the probe measures it.
- **Every decision path judges HDR**, not only search: the wanted index,
  imports (which measure the incoming file once, for the truncation check
  and the HDR evidence together), the placement policy and delivery
  cleanup. Without that, a grab meant to replace an 8.1 file with FEL would
  import beside it — the two-files failure of ADR 0013.
- **Seasons and the list view** carry an HDR tier only when every file
  measured the same one; a mixed season is unknown and is never hunted on
  the HDR axis.
- **Pre-flight applies whenever a profile has an HDR order or a refusal
  list**: that is when a measurement can change a decision, so there is no
  separate switch. The profile sets how many releases to probe (default 5,
  at most 10: each costs an NZB fetch against the indexer's limits), how
  many bytes (default 4 MiB, at most 16 MiB) and whether an unreadable
  release is ranked by its name or skipped. Runner's answer is one
  stateless call carrying the head as base64.
- **Every grab path probes**: interactive and automatic search, RSS, and
  season plans (packs and singles, measured before the plan is built).
- **Only the release can refuse itself.** Skipping applies to what the
  probe learned about the release — encrypted, compressed, missing
  articles, no media. A probe that could not run (a timeout, a Runner
  error, no news server answering, the pass running out of time) leaves the
  release to its name, so without a working probe search behaves as it did
  before.
- **A post does not change**, so a measurement or a release-attributable
  refusal is cached for a day (by indexer, GUID, title, size and the
  download URL's host and path, never its query with the API key); an item searched every few hours does not probe
  the same releases again. Failures are not cached.
- **The disc master** (`media_items.disc_el`) is written inside the same
  database writes that store a measurement, so no path forgets it; FEL is
  sticky. Pre-flight records it only from a release matched to the title.

### 10. Corrections: HDR-only upgrades and stream-signalled HDR10

Found when an HDR10 remux under a profile preferring Dolby Vision refused
every DV remux as "already at the target resolution":

- **Every wantable carries the measured tier.** Search, Wanted and
  automation built movie and episode wantables without it, and unknown
  counts as met. Disk state now reaches a wantable through one helper per
  kind (`onEpisode`, `movieOnDisk`), so an axis cannot be dropped by one of
  several struct literals.
- **An HDR-only upgrade the name can only suggest is measured, not
  refused.** A DV claim is never sure, so the rule above ("needs sure
  evidence") refused it before pre-flight could look. `Decide` now returns
  `hdr_unmeasured` with `Measurable` when some tier the claim could be would
  be an upgrade; interactive search, automatic search, RSS and season plans
  probe it and decide on the measurement, and keep the refusal when none is
  had. A season plan keeps an episode such a release can only suggest an
  upgrade for only when the measurement accepts it for that episode, and RSS
  queues a season search only for a release its name already accepts. Only
  usenet releases can be probed, so a torrent never makes an HDR-only
  upgrade.
- **HDR10/HLG signalled only in the bitstream** (an MKV without a Colour
  element, an MP4 without `colr`) is read from the HEVC SPS VUI; a transfer
  the container states still wins. Prober revision 3 re-reads HEVC records
  that found no HDR10/HLG.
- **The item page and the grid share one weakest-link fold**
  (`sqlite.WeakestLink`), so they cannot disagree about the HDR axis.

### 11. Corrections: a named HDR upgrade is measured, and a measurement lasts

Found when one season was downloaded about 25 times in a day. Its files
measured SDR, each release was named `HDR`, and §9 counts a stated HDR10 as
sure evidence. Season plans and RSS therefore never probed it, the import
measured SDR and placed nothing, and nothing remembered that:

- **An upgrade that rests on unmeasured HDR is marked** (`HDRUnproven`): one
  that would not be an upgrade if the release measured SDR. That is a stated
  HDR10 over an SDR file of the same quality, and a better source over an HDR
  file (`entersSDR`). Every automatic path probes it, however sure the name.
  If a client can probe but did not answer, the release waits: the item
  already has a file, so waiting costs nothing. If the release was asked and
  cannot be read, or cannot be probed at all (a torrent, no probing client),
  its name still stands and the import settles it.
- **A measurement is stored** in `release_measurements` for the title, not
  only cached. A probe speaks for one indexer post. An import speaks for the
  release name on every indexer, comes first, and is kept per episode, because
  one pack can mix HDR and SDR. An import also stores its measured resolution,
  since a 2160p name on a 1080p file loops the same way. When a payload holds
  several files, the largest speaks for the release. A row an older prober
  wrote is not read (§8).
- **The outcome of an import is stored too**, in `release_outcomes`. A
  measurement cannot correct everything a name gets wrong: its source, its
  languages, or a file that refutes itself. Once a release was placed, or was
  refused on what it is, it has nothing more to give *while the file held and
  the profile's rules stay as they are*, and it is refused as no upgrade. The
  row holds a digest of that state, so losing or replacing the file, or
  changing the profile, lets the release be judged afresh. A refusal that is
  not about the release (an unverified file in the way, a newer attempt, a full
  disk, a transfer cut short) records nothing. A file that refutes itself, or was
  refused unread, speaks for its own indexer post, not for the release name: another post of the same
  release may be whole.
- **A post that keeps arriving cut short is left alone.** Such a file says
  nothing about the release, so it is still neither blocklisted nor given an
  outcome. But nothing remembered it at all, and the re-grab cap is a rolling
  window that only paces a loop: one post that advertised a third of its file
  was fetched three times a day for twelve days. Each download in which a post
  arrives short is now a row in `release_short_deliveries`, per episode. One is
  tried again; at two, automatic decisions refuse that post (`cut_short`).
  This does not depend on the file held or the profile, because a post does
  not grow. A delivery of the whole file clears it. Without a GUID an
  indexer's posts of one name cannot be told apart, and stand together.
- **Every automatic decision reads a release through that store**, the
  dispatch of an admitted season plan included. Dispatch used to judge the
  name alone, so a release only a measurement had accepted was admitted and
  then refused.
- **A season search probes past the profile's limit** by at most one release
  per episode that the best few do not cover; otherwise a season of
  single-episode releases would leave the later episodes waiting.
- **A probe that did not answer, or a head nobody could read, goes to the back of the queue** for a day, and
  a post whose answer is still cached takes no slot. Otherwise a few dead posts
  at the top would keep every slot, and the releases below them would wait for
  a measurement that never comes.
- **An automatic replacement waits like any other grab.** A person's own choice
  in the search list does not.

### 12. Built: profile 10 (AV1)

- **Codec determines the family.** AV1 with Dolby Vision is classified in
  the P10 family regardless of the recorded profile; the record and its
  label remain as written. A non-AV1 record claiming P10 remains `dv`.
  An AV1 RPU without a record implies P10, with no invented compatibility
  ID. The RPU indicates either no usable base or a compatible base.
- **Two ranked tiers** distinguish `dv-p10` (usable base) from
  `dv-p10-0` (no usable base). `dv-p10-any` represents an unknown base
  and expands to both. `dv` continues to expand to the HEVC tiers.
  AV1 playback capability is independent of HEVC Dolby Vision capability.
- **The first temporal unit supplies frame facts.** AV1 carries Dolby
  Vision in an ITU-T T.35 metadata OBU with an EMDF wrapper. HDR10+ uses
  T.35 too. The native walkers skip picture data and read bounded metadata
  bodies. AV1 has no enhancement layer.
- **Names cannot establish the base.** `P10`, `DVP10`, or DV with AV1
  claims `dv-p10-any` even with a companion HDR tag. Explicit P5/P7/P8
  claims retain their existing precedence. A name alone can trigger refusal only
  when both P10 tiers are rejected. A probe can settle either tier.
- **Saved policies remain unchanged.** A held P10 file counts at the top
  of an order naming neither P10 tier, preventing churn. A release of an
  unlisted tier still ranks below listed tiers. New device derivation
  proposes refusing P10 without a usable base when AV1 DV is unsupported.
- **Refresh measured facts and the grid separately.** Prober revision 4
  re-reads AV1 records. A migration refreshes the derived tier column for
  existing AV1 DV records immediately. Saved profiles are not migrated;
  older release measurements expire by the usual revision rule.
- **Base-layer limits.** The exact sub-profile is displayed when a record
  supplies it. Like P8, the shared compatible tier assumes HDR10 for
  non-DV playback, which is inaccurate for SDR and HLG bases. The
  [Dolby profile table](https://ott.dolby.com/OnDelKits/Dolby_Vision_Online_Delivery_Kit/v1/Documentation/Specs/Visio_Profiles/help_files/topics/c_dovi_profiles_public.html)
  lists P10 with CCIDs 0, 1 and 4. It lists 2 for P9 and 6 for P7.
  The observed 10.6 file is labelled from its record and treated as
  compatible; 10.2 and 10.6 are not listed as P10 combinations in that
  table. Do not infer Dolby's P10 support for them from the global IDs.

### 13. Corrections: a file is not replaced by the release it came from (2027-01-01)

A library of 7,124 files had 207 whose release name says HDR or Dolby Vision
and whose record said SDR. The ones that could be dated were measured before
prober revision 2. Their searches fetched the release they already held, again
and again. These rules replace what the sections above say where they differ:

- **A stale record does not say SDR.** When `Info.Outdated()` and nothing in
  the record shows Dolby Vision, the tier is unknown wherever the newer prober
  could have found more, so it neither loses to an HDR release nor counts as a
  gap to close. Migration 0110 blanks the derived column to match.
- **Every outdated record is measured again**, also one whose quality came from
  a file name, a release name or a person. Where the *source* of a quality was
  learned says nothing about whether the HDR facts are current. The source
  stays as it was, and a re-read that fails keeps the record it had.
- **A held file speaks for its release.** What a library file measured as
  overrides what its release claims when that release is offered again, also for
  files imported before release memory existed.
- **A prober revision retires only the release measurements it could change.**
  Raising `ProberRevision` for AV1 no longer discards every HEVC measurement.
- **An episode is checked against its own runtime** where the metadata gives
  one. A series' single runtime made good short episodes implausible, so they
  were fetched forever.

## Consequences

- One more binary format we own (the DV config record and enough RPU to
  classify the EL). It is small, documented, and fuzzed like the rest.
- Search cost grows by a few MiB per probed candidate. The default probes
  five; Runner's probe log shows the share of bandwidth.
- Obfuscated or encrypted releases stay ranked by claim, below measured
  ones; that is the honest order, not a penalty.
- Existing profiles are unchanged until someone sets an HDR order.

## Alternatives considered

- **Name-only DV ranking.** Cheapest, and wrong exactly where it matters:
  names do not say FEL versus MEL, and "DV" WEB-DLs are often P5.
- **Runner interprets the bytes.** Would duplicate the prober in a second
  codebase and let pre-flight and post-import answers drift. Runner returns
  bytes, Curator decides.
- **Download first, measure, then delete.** Measures perfectly and wastes
  tens of GB per wrong guess.
- **ffprobe required.** Rejected for the same reasons as ADR 0013 §2; it
  stays an optional second path mapped onto the same struct.
