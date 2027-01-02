import type { SeriesMonitorMode } from './monitoring'
// Hand-written client for the Phase 0 API surface. The OpenAPI spec
// (internal/api/openapi.yaml) is the source of truth; client codegen from the
// spec is planned once the surface grows (blueprint §7).

export interface SystemStatus {
  appName: string
  version: string
  commit: string
  goVersion: string
  os: string
  arch: string
  startedAt: string
  uptimeSeconds: number
  dataDir: string
  dbSchemaVersion: number
}

export type HealthStatus = 'ok' | 'warning' | 'error'

export interface HealthCheck {
  name: string
  status: HealthStatus
  message?: string
  checkedAt: string
}

export interface HealthReport {
  overall: HealthStatus
  checks: HealthCheck[]
}

export interface TaskState {
  name: string
  intervalSeconds: number
  running: boolean
  lastRunAt?: string
  lastDurationMs?: number
  lastError?: string
  nextRunAt?: string
}

export interface BusEvent {
  type: string
  ts: string
  payload: unknown
}

// ---- Phase 1: library ----

export type MediaKind = 'movie' | 'series' | 'book'
export type BookType = 'ebook' | 'audiobook'

export interface BookEditionSummary {
  bookType: BookType
  monitored: boolean
  fileCount: number
}

export interface SeasonAvailability { number: number; expected: number; present: number; offloaded: number; unknownDates: number }
export interface Availability {
 catalog: 'present' | 'absent' | 'ambiguous' | 'unknown'
 presence: 'present' | 'partial' | 'missing' | 'offloaded' | 'unknown'
 libraryItemId?: number
 copyId: number
 expected: number
 present: number
 offloaded: number
 acquisition: 'none' | 'active' | 'unknown'
 checkedAt?: string
 reason?: string
 seasons?: SeasonAvailability[]
}
export interface LibrarySeedPage {items: SearchResult[]; hasMore: boolean}
export interface LibraryShelf {title: string; source: string; seed: SearchResult; items: SearchResult[]}

export interface MediaItemSummary {
 availability?: Availability
  id: number
  kind: MediaKind
  title: string
  year: number
  author: string // books only; '' otherwise
  /** Primary edition retained for wire compatibility. */
  bookType?: BookType
  /** Every independently curated edition this work owns. */
  bookTypes?: BookType[]
  /** Per-edition state used by the Ebook and Audiobook library views. */
  bookEditions?: BookEditionSummary[]
  posterPath: string
  monitored: boolean
  /** Offloaded (ADR 0028): a movie whose files were deleted on purpose, or a show with an offloaded episode. */
  offloaded?: boolean
  /** Shows only: how many episodes are offloaded. */
  offloadedEpisodes?: number
  path: string
  rating: number // provider scale: TMDB /10, Open Library /5
  ratingVotes: number // 0 = no rating known
  ratings: Rating[] // all known ratings, labeled by source
  /** Which provider this came from, or 'manual' when none did (ADR 0012). */
  source?: string
  /** Weakest quality among the item's files, for display; '' if none. */
  quality?: string
  /** The profile's target — the point at which hunting stops (ADR 0014). */
  qualityTarget?: string
  /** Whether the SOURCE half of `quality` is measured or claimed, not guessed. */
  qualityVerified?: boolean
  /** missing · seeking · met · capped; '' when undetermined. */
  upgrade?: '' | 'missing' | 'seeking' | 'met' | 'capped'
  /**
   * When `upgrade` is seeking for a reason the quality target does not
   * explain — today the audio-language rule (ADR 0022) — the reason, server
   * rendered: "no English audio on disk (German only)". Absent otherwise.
   */
  upgradeReason?: string
  /**
   * Declared audio languages every primary-copy file carries (ADR 0022),
   * canonical codes. Absent when any track is untagged or unmeasured —
   * absence is only a fact once every track has declared itself.
   */
  audioLanguages?: string[]
  episodeCount: number // monitored episodes aired to date (series)
  episodeFileCount: number // of those, how many have a file
  fileCount: number // files on disk (movies/books completeness)
  addedAt: string // ISO timestamp — drives the "recently added" sort
}

export interface Rating {
  source: string // tmdb | openlibrary | imdb | rt | metacritic
  value: number // in the source's native scale
  votes?: number
  scale: number // 10, 5, or 100
}

export const RATING_SOURCE_LABELS: Record<string, string> = {
  tmdb: 'TMDB',
  tvmaze: 'TVmaze',
  openlibrary: 'Open Library',
  imdb: 'IMDb',
  rt: 'Rotten Tomatoes',
  metacritic: 'Metacritic',
}

// fmtRatingValue renders a rating in its native scale: 94/100 → "94%",
// 4.3/5 → "4.3/5", 8.4/10 → "8.4".
export function fmtRatingValue(r: Rating): string {
  if (r.scale === 100) return `${Math.round(r.value)}%`
  if (r.scale === 5) return `${r.value.toFixed(1)}/5`
  return r.value.toFixed(1)
}

export interface ExternalIds {
  tmdb: number
  imdb?: string
  tvdb?: number
  isbn13?: string
  olid?: string
  asin?: string
}

export interface EpisodeInfo {
  id: number
  seasonNumber: number
  episodeNumber: number
  title: string
  airDate: string
  monitored: boolean
  offloaded?: boolean
  hasFile: boolean
}

export interface SeasonInfo {
  number: number
  monitored: boolean
  offloaded?: boolean
  episodes: EpisodeInfo[]
}

export interface MediaFileInfo {
  id: number
  copyId?: number // which quality copy/book edition owns this file; absent/0 = primary
  path: string
  size: number
  episodeIds: number[]
  /** Recorded quality, e.g. "WEB-DL 1080p"; '' when nothing could be determined. */
  quality?: string
  /** Where `quality` came from (ADR 0013). */
  provenance?: '' | 'probe' | 'filename' | 'release' | 'manual' | 'failed' | 'implausible'
  /** Badge text for `provenance`, rendered server-side. */
  provenanceLabel?: string
  /** Whether the SOURCE half of `quality` is trustworthy enough to replace on. */
  verified?: boolean
  /** Measured facts as one line: "1080p · HEVC · HDR10 · TrueHD · 23 Mbps". */
  facts?: string
  /** The measured HDR tier (ADR 0031); absent when the file was never measured. */
  hdrTier?: HDRTier
  /** The measured Dolby Vision record, when the file carries one. */
  dolbyVision?: DolbyVision
  /**
   * Why this file's own measurements cannot be true, in one sentence.
   * Empty for every file that adds up. When set, the file is not counted
   * toward the item being satisfied, so the search for a real copy goes on.
   */
  implausible?: string
  /** The release that put this file here; empty for an adopted file. */
  sourceRelease?: string
  fileGeneration?: string
  sourceGeneration?: string
  sourceTransfer?: string
  sourcePayloadGeneration?: string
  sourceFileGeneration?: string
  sourceGuid?: string
  sourceIndexerId?: number
  sourceIndexer?: string
}

export interface ReplacementRequest {
  requestId: string
  sourceGeneration?: string
  sourceTransfer?: string
  scope: 'episodes' | 'download'
  copyId: number
  sourceFileId: number
  episodeIds?: number[]
  intent: 'replace_bad' | 'replace_quality'
  blacklistSourceRelease: boolean
  reasonCode: string
  reason: string
  observedFiles: Array<{ id: number; fileGeneration: string; observationId: string }>
}
export interface ReplacementObservation {
  observationId: string
  requestId: string
  state: 'pending' | 'ready' | 'stale' | 'failed' | string
  fileGeneration: string
  sourceGeneration?: string
  sha256?: string
  size?: number
  error?: string
}
export const startReplacementFileObservation = (itemId: number, fileId: number, request: { requestId: string; fileGeneration: string }) =>
  send<ReplacementObservation>('POST', `/library/${itemId}/files/${fileId}/replacement-observations`, request)
export const getReplacementFileObservation = (observationId: string) =>
  get<ReplacementObservation>(`/replacement-observations/${encodeURIComponent(observationId)}`)
export interface ReplacementOperation {
  operationId: string
  requestId: string
  state: string
  intent: string
  scope: string
  blacklistSourceRelease: boolean
  copyId?: number
  episodeIds?: number[]
  retryAttempts?: number
  nextAttemptAt?: string
  blockedSince?: string
  blockedWarning?: boolean
  lastError?: string
}
export const createReplacementOperation = (itemId: number, request: ReplacementRequest) =>
  send<ReplacementOperation>('POST', `/library/${itemId}/replacement-operations`, request)
export const getReplacementOperation = (operationId: string) =>
  get<ReplacementOperation>(`/replacement-operations/${encodeURIComponent(operationId)}`)
export interface LibraryReviewFlag {
  id: number
  mediaItemId: number
  mediaFileId: number
  fileGeneration: string
  reasonCode: string
  reason: string
  state: 'open'
  createdAt: string
  updatedAt: string
}
export interface LibraryLifecycleReview {
  operations: ReplacementOperation[]
  openReports: LibraryReviewFlag[]
}
export const getLibraryLifecycleReview = (itemId: number) =>
  get<LibraryLifecycleReview>(`/library/${itemId}/replacement-operations`)
export const resolveLibraryReviewFlag = (itemId: number, flagId: number, fileGeneration: string) =>
  send<void>('POST', `/library/${itemId}/review-flags/${flagId}/resolve`, { fileGeneration })
export const reportLibraryFile = (itemId: number, fileId: number, request: { fileGeneration: string; reasonCode: string; reason: string; evidence?: Record<string, unknown> }) =>
  send<void>('POST', `/library/${itemId}/files/${fileId}/report`, request)

export interface MediaCopy {
  id: number
  bookType?: BookType // present for a book edition; absent for video copies
  name: string // '' = unnamed; show the profile instead
  qualityProfileId: number
  rootFolderId: number
  path: string // '' = shares the item's folder
  monitored: boolean
}

export interface MediaCopyInput {
  bookType?: BookType
  qualityProfileId: number
  rootFolderId?: number // 0/absent = share the item's folder
  name?: string
  monitored?: boolean
}

export interface MediaItemDetail extends Omit<MediaItemSummary, 'episodeCount' | 'episodeFileCount' | 'fileCount'> {
  // quality / qualityTarget / upgrade are inherited from MediaItemSummary —
  // the detail response carries the same three fields.
  monitor?: SeriesMonitorMode
  /** The primary copy's measured HDR tier, when every file shares one (ADR 0031). */
  hdrTier?: HDRTier
  /**
   * The title's Dolby Vision disc master as measurement has shown it: 'fel'
   * once any profile 7 file or pre-flight probe measured a full enhancement
   * layer, 'mel' while only minimal ones were seen.
   */
  discEnhancementLayer?: '' | 'fel' | 'mel'
  backdropPath: string
  overview: string
  genres: string[]
  status: string
  releaseDate: string
  runtime: number
  qualityProfileId: number
  downloadPriority: number
  downloadPriorityOverride: number | null
  rootFolderId: number
  ended: boolean
  ids: ExternalIds
  seasons: SeasonInfo[]
  files: MediaFileInfo[]
  copies: MediaCopy[]
  addedAt: string
  aliases: TitleAlias[]
  countries: CountryEvidence[]
  identitySources: IdentitySourceStatus[]
}

export interface TitleAlias {
  id: number
  title: string
  source: string
  sourceId: string
  language: string
  marketCountry: string
  scope: 'work' | 'season' | 'unsupported_numbering'
  role: 'original' | 'alternate' | 'historical' | 'manual'
  searchable: boolean
}

export interface CountryEvidence { code: string; source: string; basis: string }

export interface IdentitySourceStatus {
  source: string
  countries: CountryEvidence[]
  fetchedAt?: string
  attemptedAt?: string
  retryAfter?: string
  lastError: string
}

export interface UpdateMediaItemRequest {
  monitor?: SeriesMonitorMode
  monitored?: boolean
  qualityProfileId?: number
  downloadPriority?: number
  inheritDownloadPriority?: boolean
  rootFolderId?: number // recomputes the folder; 0 clears the assignment
  path?: string // explicit absolute folder; wins over rootFolderId
}

export interface SearchResult {
 availability?: Availability
  kind: MediaKind
  tmdbId: number
  /** Set when the series came from the provider chain rather than TMDB. */
  tvdbId?: number
  imdbId?: string
  source?: string
  hydrationSource?: string
  olid?: string
  author?: string
  title: string
  year: number
  overview: string
  posterPath: string
  inLibrary: boolean
  /** The library title this result already is (movies and series). */
  libraryItemId?: number
  /** Book editions already present for this Open Library work. */
  bookTypes?: BookType[]
}


/** Read-only display metadata. Never merge this into a SearchResult or Add request. */
export interface MetadataPreview {
  kind: MediaKind
  title: string
  overview: string
  year?: number
  author?: string
  posterPath?: string
  previewSource?: string
  genres?: string[]
  status?: string
  runtimeMinutes?: number
  ids: { tmdb?: number; tvdb?: number; imdb?: string; olid?: string }
  ownership: 'absent' | 'present' | 'ambiguous' | 'unknown'
  libraryItemId?: number
  bookTypes?: BookType[]
  addability: 'supported' | 'unsupported' | 'conflict'
  addBlockReason?: string
}

export interface AddMediaRequest {
  kind: MediaKind
  tmdbId?: number
  tvdbId?: number
  imdbId?: string
  hydrationSource?: string
  olid?: string
  bookType?: BookType
  rootFolderId?: number
  qualityProfileId?: number
  downloadPriority?: number
  monitored?: boolean
  monitor?: SeriesMonitorMode
  searchNow?: boolean
}

/** What a root folder holds. 'mixed' means "ask" — ADR 0009. */
export type RootKind = MediaKind | 'mixed'

export interface RootFolder {
  id: number
  path: string
  kind: RootKind
  /** Adoption applies matches here without asking. Off until confirmed. */
  autoAdopt?: boolean
  freeBytes: number
  accessible: boolean
}

export interface DirEntry {
  name: string
  path: string
  registered: boolean
}

export interface BrowseResult {
  path: string
  parent: string
  dirs: DirEntry[]
}

export interface AdoptionCandidate {
  kind: MediaKind
  tmdbId: number
  /** Set when the series came from the provider chain rather than TMDB (ADR 0011). */
  tvdbId?: number
  /** Which provider produced it ("tmdb", "tvmaze") — display only. */
  source?: string
  olid?: string
  author?: string
  title: string
  /**
   * Other names this work is released under that the folder's name actually
   * matches — usually absent. It is why "Cunk on Life" can be the answer for
   * a folder called "Cunk's Quest for Meaning".
   */
  altTitles?: string[]
  year: number
  overview?: string
  posterPath?: string
}

export interface Proposal {
  rootFolderId: number
  path: string
  name: string
  parsedTitle: string
  parsedYear: number
  kind?: MediaKind
  confidence: 'exact' | 'ambiguous' | 'none'
  candidates: AdoptionCandidate[]
  /**
   * The folder that already holds the leading candidate, when that candidate
   * only answers to this folder through an alternate title. The umbrella case:
   * a provider filing a franchise under one title lists every part of it among
   * that title's alternate names, so several folders match one entry.
   */
  heldBy?: string
  /** Other folders in this batch leading with the same entry, same route. */
  sharedWith?: string[]
}

export interface ReviewCounts {
  total: number
  ambiguous: number
  none: number
  movie: number
  series: number
  book: number
  /** Entries from mixed roots, where no kind was resolved. */
  unknown: number
}

export interface ReviewPage {
  items: Proposal[]
  total: number
  offset: number
  limit: number
  counts: ReviewCounts
}

export interface AdoptResult {
  adopted: Proposal[]
  review: Proposal[]
  failures: string[]
}

export interface IgnoredPath {
  path: string
  reason: string
  ignoredAt: string
}

export interface UnmatchedDir {
  rootFolderId: number
  path: string
  name: string
}

export interface MissingItem {
  reason?: 'missing' | 'inaccessible' | 'not_directory'
  id: number
  kind: MediaKind
  title: string
  path: string
}

export interface ScanReport {
  scannedAt: string
  rootsScanned: number
  itemsScanned: number
  filesLinked: number
  filesRemoved: number
  skippedDirs?: number
  ignoredDirs?: number
  /** True count; unmatchedDirs may be a capped prefix of it. */
  unmatchedTotal?: number
  unmatchedDirs: UnmatchedDir[]
  missingPaths: string[]
  missingItems?: MissingItem[]
}

/** The profile a newly added item gets when the add form does not name one.
 *  Always fully populated on read — the server resolves built-in fallbacks, so
 *  the settings screen can never show a blank where a default is in force. */
export interface DefaultProfiles {
  movie: number
  series: number
  book: number
  audiobook: number
}

export interface Settings {
  semanticRankingEnabled?: boolean
  tmdbApiKeyConfigured: boolean
  tmdbApiKeyHint: string
  omdbApiKeyConfigured?: boolean
  omdbApiKeyHint?: string
  traktClientIdConfigured?: boolean
  traktClientIdHint?: string
  apiKey?: string
  authRequired?: boolean
  scanSkipPatterns?: string
  completedRoots?: string
  activityRetentionDays?: number
  defaultProfiles?: DefaultProfiles
}

/** An API failure that still carries its HTTP status, so callers can tell a
 *  resolvable conflict (409) from a flat rejection (400). */
export class ApiError extends Error {
  status: number
  code?: string
  activeRunId?: string
  constructor(message: string, status: number, code?: string, activeRunId?: string) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.activeRunId = activeRunId
  }
}

async function parseError(res: Response, fallback: string): Promise<never> {
  let msg = fallback
  let code: string | undefined
  let activeRunId: string | undefined
  try {
    const body = (await res.json()) as { message?: string; code?: string; activeRunId?: string }
    if (body.message) msg = body.message
    code = body.code
    activeRunId = body.activeRunId
  } catch {
    /* keep fallback */
  }
  throw new ApiError(msg, res.status, code, activeRunId)
}

async function get<T>(path: string,principal?:string): Promise<T> {
  const res = await fetch(`/api/v1${path}`,{headers:principal?{'X-Curator-Principal':principal}:undefined})
  if (!res.ok) await parseError(res, `GET ${path}: ${res.status} ${res.statusText}`)
  return res.json() as Promise<T>
}

async function send<T = void>(method: string, path: string, body?: unknown,principal?:string): Promise<T> {
  const res = await fetch(`/api/v1${path}`, {
    method,
    headers: {...(body!==undefined?{'Content-Type':'application/json'}:{}),...(principal?{'X-Curator-Principal':principal}:{})},
    body: body !== undefined ? JSON.stringify(body) : undefined,
  })
  if (!res.ok) await parseError(res, `${method} ${path}: ${res.status} ${res.statusText}`)
  // Success bodies may be empty regardless of status (e.g. the /test
  // endpoints return a bare 200) — never let JSON parsing turn a success
  // into an error.
  const text = await res.text()
  if (!text) return undefined as T
  return JSON.parse(text) as T
}

export const getLibrary = (kind?: MediaKind) =>
  get<MediaItemSummary[]>(`/library${kind ? `?kind=${kind}` : ''}`)
export const getLibraryItem = (id: number) => get<MediaItemDetail>(`/library/${id}`)
export interface PlacementSuggestion {
  rootFolderId: number
  path: string
}
export const getLibraryPlacementSuggestion = (id: number) =>
  get<PlacementSuggestion>(`/library/${id}/placement-suggestion`)
export const addLibraryItem = (req: AddMediaRequest) =>
  send<MediaItemDetail>('POST', '/library', req)
export const repairLibraryFolder = (id: number, expectedPath: string, path: string) =>
  send('POST', `/library/${id}/repair-folder`, { expectedPath, path })
export const deleteLibraryItem = (id: number) => send('DELETE', `/library/${id}`)
export const addLibraryAlias = (id: number, title: string, searchable = false) =>
  send<TitleAlias>('POST', `/library/${id}/aliases`, { title, searchable })
export const deleteLibraryAlias = (id: number, aliasId: number) =>
  send<void>('DELETE', `/library/${id}/aliases/${aliasId}`)
/** Re-measure an item's files, ignoring the already-probed cache. */
export const reprobeLibraryItem = (id: number) =>
  send<{ files: number }>('POST', `/library/${id}/probe`)
export const searchMetadata = (kind: MediaKind, query: string) =>
  get<SearchResult[]>(`/metadata/search?kind=${kind}&query=${encodeURIComponent(query)}`)

/** One browse row on offer (ADR 0015). Metadata about the row, not its
 *  contents — those cost an upstream request and come from getDiscoverItems. */
export interface DiscoverList {
  id: string
  title: string
  /** What the row actually measures. "Trending" is a different number at
   *  each provider, so the row heading alone is not enough to read it by. */
  blurb: string
  kind: MediaKind
  source: string
}

export const getDiscoverLists = () => get<DiscoverList[]>('/discover/lists')
export const getDiscoverItems = (list: string, page = 1) =>
  get<SearchResult[]>(`/discover/items?list=${encodeURIComponent(list)}&page=${page}`)
export const getRootFolders = () => get<RootFolder[]>('/rootfolders')
export const addRootFolder = (path: string, kind: RootKind) =>
  send<RootFolder>('POST', '/rootfolders', { path, kind })
export const updateRootFolderKind = (id: number, kind: RootKind) =>
  send<RootFolder>('PATCH', `/rootfolders/${id}`, { kind })
export const deleteRootFolder = (id: number) => send('DELETE', `/rootfolders/${id}`)
export const browseFilesystem = (path: string) =>
  get<BrowseResult>(`/filesystem?path=${encodeURIComponent(path)}`)
export const runAdoption = () => send<AdoptResult>('POST', '/library/adopt')
export const adoptOne = (path: string, pick: AdoptionCandidate, force = false) =>
  send('POST', '/library/adopt/one', {
    path,
    kind: pick.kind,
    tmdbId: pick.tmdbId || undefined,
    tvdbId: pick.tvdbId || undefined,
    olid: pick.olid || undefined,
    title: pick.title,
    year: pick.year,
    force: force || undefined,
  })
export const adoptExact = () => send<AdoptResult>('POST', '/library/adopt/exact')

/** ADR 0012: a record no provider backs, for media none of them has right. */
export interface ManualEntryRequest {
  kind: MediaKind
  title: string
  year?: number
  author?: string
  overview?: string
  path: string
}
export const addManualEntry = (req: ManualEntryRequest) =>
  send<MediaItemDetail>('POST', '/library/manual', req)
export const rescanManualEntry = (id: number) =>
  send<MediaItemDetail>('POST', `/library/${id}/rescan`)
export const setRootAutoAdopt = (rootFolderId: number, autoAdopt: boolean) =>
  send('POST', '/library/adopt/confirm', { rootFolderId, autoAdopt })
export const getReviewQueue = (
  kind: MediaKind | undefined,
  q: string,
  limit: number,
  offset: number,
) =>
  get<ReviewPage>(
    `/library/review?${kind ? `kind=${kind}&` : ''}q=${encodeURIComponent(q)}` +
      `&limit=${limit}&offset=${offset}`,
  )
export const getIgnoredDirs = () => get<IgnoredPath[]>('/library/scan/ignored')
export const ignoreDir = (path: string, reason = '') =>
  send('POST', '/library/scan/ignored', { path, reason })
export const unignoreDir = (path: string) =>
  send('DELETE', `/library/scan/ignored?path=${encodeURIComponent(path)}`)
export const getSettings = () => get<Settings>('/settings')
export const updateSettings = (patch: {
  semanticRankingEnabled?: boolean
  tmdbApiKey?: string
  omdbApiKey?: string
  traktClientId?: string
  authRequired?: boolean
  authUsername?: string
  authPassword?: string
  scanSkipPatterns?: string
  completedRoots?: string
  activityRetentionDays?: number
  defaultProfiles?: Partial<DefaultProfiles>
}) => send('PUT', '/settings', patch)

export type RecommendationTheme = 'gay_male' | 'lesbian' | 'lgbtq' | 'coming_of_age' | 'found_family' | 'political_drama' | 'space_exploration'
export interface RecommendationFilters {
  theme?: RecommendationTheme | null
  centralThemeOnly?: boolean
  genres?: number[]
  originalLanguage?: string | null
  yearFrom?: number | null
  yearTo?: number | null
  excludeTeenFocus?: boolean
  hideInLibrary?: boolean
}
export interface RecommendationRequest { kind: 'series'; query?: string; seed?: { provider: 'tmdb' | 'tvdb'; id: string } | null; filters?: RecommendationFilters; limit?: number }
export interface RecommendationResult {
  key: string; item: SearchResult; ownership: 'absent' | 'present' | 'ambiguous' | 'unknown'
  libraryItemId?: number; addability: 'supported' | 'unsupported' | 'conflict'
  themeEvidence: 'central' | 'present' | 'unknown' | 'contradicted'
  reasons: { code: string; source: string; field: string; value: string; fetchedAt: string }[]; fetchedAt: string
}
export interface RecommendationResponse {
  state: 'ready' | 'needs_refinement'; applied: { query: string; rankingText: string; filters: RecommendationFilters; seed?: { provider: 'tmdb' | 'tvdb'; id: string }; interpretationVersion: string }
  ranking: 'semantic' | 'metadata_only'; modelState: string; coverage: 'bounded' | 'partial'
  retrievedCount: number; checkedCount: number; eligibleCount: number; hiddenOwnedCount: number; returnedCount: number
  warnings: { code: string; message: string }[]; results: RecommendationResult[]
}
export interface RecommendationStatus { modelState: string; providerConfigured: boolean; message: string; themes: { key: RecommendationTheme; label: string }[] }
export async function recommendSeries(body: RecommendationRequest, signal?: AbortSignal): Promise<RecommendationResponse> {
  const response = await fetch('/api/v1/metadata/recommendations', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body), signal })
  if (!response.ok) await parseError(response, 'Discovery is unavailable.')
  return response.json() as Promise<RecommendationResponse>
}
export const getRecommendationStatus = () => get<RecommendationStatus>('/metadata/recommendations/status')
export const installRecommendationModel = () => send('POST', '/metadata/recommendations/model/install')
export const removeRecommendationModel = () => send('DELETE', '/metadata/recommendations/model')
export interface ScanStatus {
  requestedAt?: string
  id?: number
  state: 'idle' | 'queued' | 'running' | 'completed' | 'failed'
  attempts?: number
  error?: string
}
export const getScanStatus = () => get<ScanStatus>('/library/scan')
export const triggerScan = () => send<ScanStatus>('POST', '/library/scan')
export const getScanReport = async (): Promise<ScanReport | null> => {
  const res = await fetch('/api/v1/library/scan/report')
  if (res.status === 404) return null
  if (!res.ok) await parseError(res, `scan report: ${res.status}`)
  return res.json() as Promise<ScanReport>
}

// ---- Phase 2: acquisition ----

export interface Quality {
  source: string
  resolution: number
  display: string
}

const EBOOK_SOURCES = new Set(['pdf', 'mobi', 'azw3', 'epub'])
const AUDIOBOOK_SOURCES = new Set(['mp3', 'wma', 'aac', 'ogg', 'opus', 'm4a', 'm4b', 'flac', 'wav'])
/** The book medium a profile's target source belongs to; undefined for video. */
export const bookTypeForSource = (source: string): BookType | undefined => {
  if (EBOOK_SOURCES.has(source)) return 'ebook'
  if (AUDIOBOOK_SOURCES.has(source)) return 'audiobook'
  return undefined
}

/**
 * A profile is a target, an optional floor, and an upgrades switch (ADR 0014).
 * `sentence` is rendered by the server so every surface describes a profile
 * with exactly the same words — the old model needed each client to explain
 * why "Any" stopped at 1080p, and no two of them explained it the same way.
 */
export interface QualityProfile {
  id: number
  name: string
  target: Quality
  floor?: Quality
  upgradesAllowed: boolean
  downloadPriority: number
  /**
   * Required audio languages (ADR 0022), canonical ISO 639-1 codes; any one
   * of them satisfies. A file carrying none of them keeps the item wanted at
   * any quality, and a release whose name advertises none is refused. Absent
   * or empty means no requirement.
   */
  audioLanguages?: string[]
  /** Preferred HDR tiers, best first (ADR 0031); absent = no opinion. */
  hdrOrder?: HDRTier[]
  /** HDR tiers the profile never takes. */
  hdrReject?: HDRTier[]
  /** Groups of tiers that rank as one: the device renders them identically. */
  hdrTies?: HDRTier[][]
  /** How releases are measured before grabbing; applies with an HDR order or refusals. */
  preflight?: PreflightPolicy
  sentence: string
  /** How many items/copies/lists use it; non-zero means delete is refused. */
  inUse?: number
}

/**
 * An HDR presentation (ADR 0031). Profiles order and refuse the first ten;
 * dv-p10-any (unknown base), dv-p7 (EL type unknown), dv (profile unknown) and '' only describe what was
 * seen.
 */
export type HDRTier =
  | 'dv-p7-fel' | 'dv-p7-mel' | 'dv-p8' | 'dv-p10' | 'hdr10plus' | 'hdr10' | 'hlg' | 'dv-p5' | 'dv-p10-0' | 'sdr'
  | 'dv-p7' | 'dv-p10-any' | 'dv' | ''

/** One selectable HDR tier, from GET /hdr-tiers. */
export interface HDRTierOption {
  tier: HDRTier
  label: string
}

/** A profile's pre-flight probe policy (ADR 0031). Zero values mean the defaults. */
export interface PreflightPolicy {
  /** How many of the best releases to probe; 0 = 5, 1000 = every one. */
  top?: number
  /** Bytes per probe; 0 = 4 MiB, at most 16 MiB. */
  bytes?: number
  /** Refuse a release whose head cannot be read, instead of ranking it by name. */
  skipUnreadable?: boolean
}

/** The measured Dolby Vision record of a file or probed release (ADR 0031). */
export interface DolbyVision {
  profile: number
  level?: number
  rpu: boolean
  el: boolean
  bl: boolean
  /** 0 none (P5 or 10.0) unless rpuBase is set, 1 HDR10, 2 SDR, 4 HLG, 6 UHD Blu-ray HDR10. */
  blCompatId: number
  rpuBase?: 'none' | 'compatible'
  /** '' when the first RPU could not be read. */
  elType?: '' | 'none' | 'mel' | 'fel'
  cmVersion?: '' | '2.9' | '4.0'
  maxCll?: number
  maxFall?: number
  masteringMaxNits?: number
  source: 'config' | 'rpu'
  /** "DV P7 FEL", "DV 8.1", "DV 10.N", "DV P5". */
  label: string
}

/** What a release's name claims, or a probe measured, about its HDR. */
export interface ReleaseHDR {
  tier: HDRTier
  label: string
  dvProfile?: number
  elType?: '' | 'none' | 'mel' | 'fel'
  confidence?: '' | 'high' | 'medium' | 'low'
  measured: boolean
}

/** What a pre-flight probe found (ADR 0031). */
export interface ProbeEvidence {
  status: 'measured' | 'unavailable' | 'failed'
  /** encrypted | compressed | missing_articles | no_media | unreadable */
  reason?: string
  detail?: string
  file?: string
  path?: string[]
  articles?: number
  missing?: number
  bytes?: number
  millis?: number
  container?: string
  facts?: string
  tier?: HDRTier
  dolbyVision?: DolbyVision
}

export interface ProfileInput {
  name: string
  target: { source: string; resolution?: number }
  floor?: { source: string; resolution?: number }
  upgradesAllowed?: boolean
  downloadPriority?: number
  /** Codes from GET /languages. Omit or send empty for no requirement. */
  audioLanguages?: string[]
  /** Tiers from GET /hdr-tiers, best first; empty for no opinion. */
  hdrOrder?: HDRTier[]
  hdrReject?: HDRTier[]
  hdrTies?: HDRTier[][]
  preflight?: PreflightPolicy
}

/** One playback device a plurx connection reports, and the order it suggests (ADR 0031). */
export interface HDRDevice {
  source: string
  id: string
  user: string
  device: string
  client: string
  lastSeenAt: number
  dolbyVision: boolean
  /** Decodes a profile 7 enhancement layer. */
  fel: boolean
  profile5: boolean
  profile10: boolean
  hdr10: boolean
  hlg: boolean
  hdr10plus: boolean
  hdrOrder: HDRTier[]
  hdrTies: HDRTier[][]
  hdrReject: HDRTier[]
}

export interface HDRDevices {
  devices: HDRDevice[]
  errors: { source: string; message: string }[]
}

/** One selectable audio language, from GET /languages (ADR 0022). */
export interface LanguageOption {
  /** Canonical ISO 639-1 code ("en"). */
  code: string
  /** Display name ("English"). */
  name: string
}

export interface IndexerInput {
 dailyRequestCap?: number
  name: string
  url: string
  apiKey?: string
  protocol: 'torrent' | 'usenet'
  categories?: number[]
  enabled?: boolean
}

export interface Indexer extends IndexerInput {
  id: number
}

/** One release from an indexer search test, as a sample of what came back. */
export interface IndexerSearchTestRelease {
  title: string
  size: number
  publishDate?: string
  /** Present only when the indexer reported seeders. */
  seeders?: number
}

/** What an indexer search test found: the count and the first few releases. */
export interface IndexerSearchTestResult {
  /** The terms searched; blank means the latest releases. */
  query: string
  count: number
  releases: IndexerSearchTestRelease[]
  durationMs: number
}

export interface PathMapping {
  remote: string // path prefix as the download client reports it
  local: string // the same location as Curator sees it
}

export interface DownloadClientInput {
  type: 'qbittorrent' | 'sabnzbd' | 'transmission' | 'deluge' | 'nzbget' | 'nzbd' | 'runner-torrent'
  name: string
  url: string
  username?: string
  password?: string
  category?: string
  enabled?: boolean
  manualApproval?: boolean
  /**
   * Delete the payload from this client once Curator has imported it.
   * Defaults on for usenet, off for torrents (still seeding).
   */
  removeCompleted?: boolean
  /** How Curator learns this client's state: poll every 30s, or hold its event stream open. */
  mode?: 'poll' | 'push'
  pathMappings?: PathMapping[]
}

export interface DownloadClientConfig extends DownloadClientInput {
  id: number
}

export interface Rejection {
  code: string
  reason: string
}

export interface MatchEvidence {
  version: number
  matched: boolean
  method?: string
  code?: string
  reason: string
  originalTitle?: string
  parsedTitle?: string
  targetTitle?: string
  matchedTitle?: string
  matchedId?: { provider: string; value: string }
  country?: string
  warnings?: string[]
}

export interface ReleaseCandidate {
  title: string
  downloadUrl: string
  infoUrl?: string
  indexer: string
  protocol: string
  size: number
  seeders: number
  age: string
  quality: string
  /**
   * Audio languages the release name advertises (ADR 0022), canonical codes;
   * "mul" for a MULTi/DUAL release. A name that says nothing reads as
   * English, the scene convention.
   */
  languages?: string[]
  /** What the name claims about HDR; absent when it says nothing. */
  hdr?: ReleaseHDR
  /** What a pre-flight probe measured, when one ran (ADR 0031). */
  measuredHdr?: ReleaseHDR
  /** The pre-flight probe's evidence. */
  probe?: ProbeEvidence
  score: number
  formats?: string[]
  accepted: boolean
  isUpgrade: boolean
  rejections: Rejection[]
  match: MatchEvidence
  candidateToken: string
  /** A caution that does not decline the release — today, an implausible size. */
  warning?: string
  blacklistReason?: string
}

export interface GrabRequest {
  mediaItemId: number
  copyId?: number
  season?: number
  episode?: number
  title: string
  downloadUrl: string
  indexer?: string
  protocol: string
  size?: number
  candidateToken?: string
  intent: 'additional_copy'
  requestId: string
  downloadAnyway?: boolean
}

export interface ReleaseSearchResponse {
  candidates: ReleaseCandidate[]
  partial: boolean
  reason?: string
}

export interface HandoffEntry {
  step: string
  at: number // unix millis
  detail?: string
}

export interface ImportAttemptIdentity { generationKey: string; epoch: string }
export interface ImportAttemptStatus extends ImportAttemptIdentity { outcome: ''|'pending'|'cancelled'|'completed'; pendingPublications: number; retainedPublications: number; heldStages: number }
export interface ImportReview { attempt: ImportAttemptStatus; writerActive: boolean; publications: {id:string;epoch:string;source:string;target:string;outcome:string;resolution:string}[]; stages: {id:string;source:string;target:string;stage:string;state:string}[] }
export const getImportReview = (id:number) => get<ImportReview>(`/queue/${id}/import-review`)
export const resolveImportReview = (id:number, identity:ImportAttemptIdentity, action:string, ids:string[],acknowledged:boolean) => send('POST',`/queue/${id}/import-review`,{generationKey:identity.generationKey,epoch:identity.epoch,action,ids,acknowledged})

export interface QueueItem {
 importControl?: ImportAttemptStatus
 planId?: number
 planState?: string
 submissionPhase?: string
 reservationActionable?: boolean
 parkedReason?: string
 selection?: SeasonSelection
  control?: { version: number; revision: string; lifecycle: string; cause: string; stage: string; retry_policy: string; message: string; instance: string }

  id: number
  mediaItemId: number
  copyId?: number
  clientId?: number
  title: string
  state: string
  progress: number
  protocol: string
  quality: string
  error?: string
  savePath?: string
  importPath?: string
  /** Whether the bounded Curator importer is waiting for a worker or owns one. */
  importState?: 'queued' | 'running'
  /** Why a queued import has not started: a store floor, a saturated disk or its import limit (ADR 0032). */
  importWait?: string
  importRetryAttempts?: number
  importBlockedSince?: string
  importRetryAt?: string
  handoff?: HandoffEntry[]
  addedAt: string
  /**
   * What is happening to this job right now — finer-grained than `state`,
   * and present only while something is moving. Copying into the library is
   * not a different kind of thing from downloading it, so it is the same row
   * with a different stage rather than a separate surface.
   */
  stage?: Stage
  stageSince?: string
  stageDetail?: string
  /** Which application is doing the current stage. Empty while Curator copies. */
  stagePeer?: string
  /** Absent when the stage cannot measure itself — which is not the same as 0%. */
  bytes?: number
  total?: number
  bytesPerSecond?: number
  /** Persisted explanation of why this release was accepted. */
  match?: MatchEvidence
  /** Pipeline contract v2: the recorded terminal (completed | failed | cancelled). */
  runnerOutcome?: string
  /** health | fetch | par | unpack | script | publish | io | identity | hold_expired, or Curator's own submit | lost | parked. */
  runnerReason?: string
  fetchCause?: string
  blamesRelease?: boolean
  /** Curator's own terminal: any later Runner fact re-opens it. */
  provisional?: boolean
  /** When the row's current state becomes overdue. */
  deadlineAt?: string
  stateEnteredAt?: string
  /** A held row past its deadline: Runner has not reported since. Never a Curator failure. */
  stale?: boolean
  heldReason?: string
  publications?: QueuePublication[]
}

/** One Runner generation and what became of each of its files. */
export interface QueuePublication {
  id: number
  generation?: string
  kind: string
  state: string
  cohort: string
  path: string
  manifestSource?: string
  error?: string
  cleanupApprovedAt?: string
  cleanupPausedAt?: string
  cleanupState?: 'queued' | 'running'
  cleanupReason?: string
  /** The environment is holding it: it waits, retried on the ladder, never ended by its deadline. */
  held?: boolean
  heldReason?: string
  heldSince?: string
  files: QueuePublicationFile[]
}

/** The line a held publication shows: why it waits and since when. */
export function publicationHoldText(p: Pick<QueuePublication, 'held' | 'heldReason' | 'heldSince'>, now: Date = new Date()): string | null {
  if (!p.held) return null
  const why = p.heldReason?.trim() || 'the environment cannot take it now'
  if (!p.heldSince) return `Held: ${why}`
  const since = new Date(p.heldSince)
  const minutes = Math.max(0, Math.round((now.getTime() - since.getTime()) / 60000))
  const age = minutes < 60 ? `${minutes} min` : minutes < 48 * 60 ? `${Math.round(minutes / 60)} h` : `${Math.round(minutes / 1440)} d`
  return `Held ${age}: ${why}`
}

export interface QueuePublicationFile {
  path: string
  bytes?: number
  outcome: string
  discardReason?: string
  reason?: string
  libraryPath?: string
  removed?: boolean
}

export type PublicationFileAction = 'place' | 'discard' | 'keep'

export interface ScannedFile {
  path: string
  name: string
  size: number
  kind: string // 'video' | 'book'
  quality: string
  season: number // -1 when not a series file
  episodes: number[]
  snapshotIdentity?: string
  /** Subtitle files that travel with this video (one-level listing only). */
  subtitles?: number
  /** The runner delivery this file is part of; placed through Resolve. */
  publication?: ScannedPublication
  /** Why this entry cannot be imported (a symlink, an unreadable file). */
  skipped?: string
}

export interface ScannedPublication {
  downloadId: number
  publicationId: number
  /** Relative to the publication. */
  path: string
  outcome: string
}

export interface EpisodeTarget { path: string; season: number; episodes: number[] }

/** Sources a person may state for files they import by hand (a disc they
 *  ripped, say). Resolution is never stated: Curator measures it. */
export const STATED_SOURCES = [
  { value: 'remux', label: 'Remux (lossless disc copy)' },
  { value: 'bluray', label: 'Blu-ray (re-encoded)' },
  { value: 'webdl', label: 'WEB-DL' },
  { value: 'webrip', label: 'WEBRip' },
  { value: 'hdtv', label: 'HDTV' },
  { value: 'dvd', label: 'DVD' },
] as const
export type StatedSource = (typeof STATED_SOURCES)[number]['value']

export interface ImportPlanRequest {
  mediaItemId: number
  copyId?: number
  removeOriginal?: boolean
  qualitySource?: StatedSource
  files: { path: string; season?: number; episodes?: number[] }[]
}

export type ImportPlanMode = 'runner' | 'hardlink' | 'copy' | 'rename' | 'copy_remove'

export interface ImportPlanFile {
  path: string
  quality: string
  season: number
  episodes: number[]
  destination?: string
  action?: 'new' | 'replace' | 'beside'
  existing?: string
  reason?: string
  mode?: ImportPlanMode
  /** What else placing it does (a runner delivery moved here from another title). */
  note?: string
  subtitles: number
  publication?: ScannedPublication
  error?: string
}

export interface ManualImportRequest {
  path: string
  /** Exact files chosen from the scan. Empty/absent keeps the legacy whole-path behavior. */
  paths?: string[]
  mediaItemId: number
  copyId?: number
  downloadId?: number
  /** Explicitly approves only the selected current files from the legacy review cohort. */
  reviewLegacy?: boolean
  reviewLegacyFingerprint?: string
  reviewLegacyFiles?: CompletedFileSelection[]
  /** A series file's chosen episode(s), per selected path. */
  episodeTargets?: EpisodeTarget[]
  /** The source the person states for these files; recorded as set by hand. */
  qualitySource?: StatedSource
  /** Remove each loose source once its library copy is placed. */
  removeOriginal?: boolean
}

export const getProfiles = () => get<QualityProfile[]>('/profiles')
export const createProfile = (body: ProfileInput) =>
  send<QualityProfile>('POST', '/profiles', body)
export const updateProfile = (id: number, body: ProfileInput) =>
  send<QualityProfile>('PUT', `/profiles/${id}`, body)
export const deleteProfile = (id: number) => send('DELETE', `/profiles/${id}`)
/** The audio languages a profile may require, in display order (ADR 0022). */
export const listLanguages = () => get<LanguageOption[]>('/languages')
/** The HDR tiers a profile may order or refuse, in default order (ADR 0031). */
export const listHDRTiers = () => get<HDRTierOption[]>('/hdr-tiers')
/** Playback devices from the plurx connections, each with its derived HDR order. */
export const listHDRDevices = () => get<HDRDevices>('/hdr/devices')
export const getIndexers = () => get<Indexer[]>('/indexers')
export const updateIndexerBudget = (id: number, dailyRequestCap: number) => send<Indexer>('PATCH', `/indexers/${id}`, { dailyRequestCap })
export const addIndexer = (i: IndexerInput) => send<Indexer>('POST', '/indexers', i)
export const testIndexer = (i: IndexerInput) => send('POST', '/indexers/test', i)
export const testIndexerById = (id: number) => send('POST', `/indexers/${id}/test`)
/** Search test for an unsaved config: one real search, uncharged (no saved row). */
export const testIndexerSearch = (indexer: IndexerInput, query: string) =>
  send<IndexerSearchTestResult>('POST', '/indexers/search-test', { indexer, query })
/** Search test for a saved indexer, charged to its interactive allowance. */
export const testIndexerSearchById = (id: number, query: string) =>
  send<IndexerSearchTestResult>('POST', `/indexers/${id}/search-test`, { query })
export const testDownloadClientById = (id: number) => send('POST', `/downloadclients/${id}/test`)
export const deleteIndexer = (id: number) => send('DELETE', `/indexers/${id}`)
export const getDownloadClients = () => get<DownloadClientConfig[]>('/downloadclients')
export const addDownloadClient = (c: DownloadClientInput) =>
  send<DownloadClientConfig>('POST', '/downloadclients', c)
export const updateDownloadClient = (id: number, c: DownloadClientInput) =>
  send<DownloadClientConfig>('PUT', `/downloadclients/${id}`, c)
export const testDownloadClient = (c: DownloadClientInput) => send('POST', '/downloadclients/test', c)
export const deleteDownloadClient = (id: number) => send('DELETE', `/downloadclients/${id}`)
export const searchReleases = async (itemId: number, season?: number, episode?: number, copyId?: number): Promise<ReleaseSearchResponse> => {
  const p = new URLSearchParams()
  if (season !== undefined) p.set('season', String(season))
  if (episode !== undefined) p.set('episode', String(episode))
  if (copyId) p.set('copyId', String(copyId))
  const qs = p.toString()
  const path = `/library/${itemId}/releases${qs ? `?${qs}` : ''}`
  const res = await fetch(`/api/v1${path}`)
  if (!res.ok) await parseError(res, `GET ${path}: ${res.status} ${res.statusText}`)
  return {
    candidates: await res.json() as ReleaseCandidate[],
    partial: res.headers.get('X-Monarr-Search-Partial') === 'true',
    reason: res.headers.get('X-Monarr-Search-Reason') || undefined,
  }
}
export const grabRelease = (req: GrabRequest) => send<{ id: number }>('POST', '/grab', req)
export const getQueue = () => get<QueueItem[]>('/queue')

// One page of one group. `active` is everything still moving or awaiting a
// decision and is always fetched whole; the terminal groups are history and
// are paged, because "Finished" is a section that only ever grows.
export type QueueFilter = 'active' | 'imported' | 'failed'

export const getQueuePage = (filter: QueueFilter, q = '', limit = 100, offset = 0) => {
  const p = new URLSearchParams({ filter, limit: String(limit), offset: String(offset) })
  if (q.trim()) p.set('q', q.trim())
  return get<QueueItem[]>(`/queue?${p.toString()}`)
}

export interface QueueSummary {
  total: number
  active: number
  counts: Record<string, number>
  retentionDays?: number
}
export const getQueueSummary = () => get<QueueSummary>('/queue/summary')
export const clearFinishedQueue = () => send<{ cleared: number }>('DELETE', '/queue/finished')
export const clearFailedQueue = () => send<{ cleared: number }>('DELETE', '/queue/failed')

export interface HistoryEvent {
  ts: string
  type: string
  mediaItemId: number
  releaseTitle: string
  data?: Record<string, unknown>
}
export const getHistory = (mediaItemId?: number, limit = 100, offset = 0) => {
  const p = new URLSearchParams({ limit: String(limit), offset: String(offset) })
  if (mediaItemId) p.set('mediaItemId', String(mediaItemId))
  return get<HistoryEvent[]>(`/history?${p.toString()}`)
}
export const removeQueueItem = (id: number, fromClient: boolean) =>
  send('DELETE', `/queue/${id}?fromClient=${fromClient}`)
/** The item page's Cancel download: cancel in the client and blocklist the release. */
export const cancelAndBlocklist = (id: number) => send('DELETE', `/queue/${id}?fromClient=true&blocklist=true`)
export const resumeQueueItem = (id: number) => send('POST', `/queue/${id}/resume`)
export const importQueueItem = (id: number) => send('POST', `/queue/${id}/import`)
export const cancelQueueImport = (id: number, identity: ImportAttemptIdentity) => send('POST', `/queue/${id}/cancel-import`,{generationKey:identity.generationKey,epoch:identity.epoch})
export const blocklistQueueItem = (id: number) => send('POST', `/queue/${id}/blocklist`)

export interface RemoveFileResult {
  path: string
  deletedFromDisk: boolean
  blocklisted?: string
  searched: boolean
  note?: string
}

export interface RemoveFileOptions {
  fromDisk?: boolean
  blocklist?: boolean
  search?: boolean
}

/**
 * removeLibraryFile drops one file from an item.
 *
 * The three options are three separate statements, which is why they are not
 * one "delete hard" flag: deleting says "I do not want this copy",
 * blocklisting says "and never take this release again". A file removed to
 * free space should not poison a release that was fine.
 */
export const removeLibraryFile = (itemId: number, fileId: number, opts: RemoveFileOptions = {}) => {
  const qs = new URLSearchParams()
  if (opts.fromDisk) qs.set('fromDisk', 'true')
  if (opts.blocklist) qs.set('blocklist', 'true')
  if (opts.search) qs.set('search', 'true')
  const q = qs.toString()
  return send<RemoveFileResult>('DELETE', `/library/${itemId}/files/${fileId}${q ? `?${q}` : ''}`)
}
export const scanImportPath = (path: string) =>
  get<ScannedFile[]>(`/import/scan?path=${encodeURIComponent(path)}`)
/** One folder's own files (no descent), with subtitles and runner delivery. */
export const scanImportFolder = (path: string) =>
  get<ScannedFile[]>(`/import/scan?path=${encodeURIComponent(path)}&depth=1`)
export const planImport = (req: ImportPlanRequest) => send<ImportPlanFile[]>('POST', '/import/plan', req)
export const getManualImportDefaultPath = () => get<{ path: string }>('/import/default-path')
export interface ManualImportAccepted {
  downloadId: number
}

export const manualImport = (req: ManualImportRequest) =>
  send<ManualImportAccepted>('POST', '/import/manual', req)

export function posterUrl(path: string, size: 'w185' | 'w342' | 'w500' = 'w342'): string {
  if (!path) return ''
  // Book covers (Open Library) arrive as absolute URLs; TMDB paths are relative.
  if (path.startsWith('http')) return path
  return `https://image.tmdb.org/t/p/${size}${path}`
}

export function fmtBytes(n: number): string {
  if (n <= 0) return '—'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  let v = n
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(v >= 100 || i === 0 ? 0 : 1)} ${units[i]}`
}

export const getStatus = () => get<SystemStatus>('/system/status')
export const getHealth = () => get<HealthReport>('/health')
export const getTasks = () => get<TaskState[]>('/system/tasks')

export async function runTask(name: string): Promise<void> {
  const res = await fetch(`/api/v1/system/tasks/${encodeURIComponent(name)}/run`, {
    method: 'POST',
  })
  if (!res.ok) throw new Error(`run ${name}: ${res.status} ${res.statusText}`)
}

// ---- formatting helpers ----

export function fmtDuration(totalSeconds: number): string {
  const s = Math.max(0, Math.floor(totalSeconds))
  const d = Math.floor(s / 86400)
  const h = Math.floor((s % 86400) / 3600)
  const m = Math.floor((s % 3600) / 60)
  const sec = s % 60
  if (d > 0) return `${d}d ${h}h ${m}m`
  if (h > 0) return `${h}h ${m}m ${sec}s`
  if (m > 0) return `${m}m ${sec}s`
  return `${sec}s`
}

/**
 * fmtRelative renders "how long ago" in at most TWO units, dropping the
 * smaller one entirely once it stops mattering.
 *
 * It used to hand fmtDuration's full breakdown straight through, which
 * produced "1h 30m 28s ago" — three units, sixteen characters, in a table
 * column narrow enough that it wrapped onto four lines and set the height of
 * every row beside it. The seconds in "an hour and a half ago" are not
 * information anybody wanted; they were just the format not knowing when to
 * stop.
 */
export function fmtRelative(iso: string | undefined, now: Date = new Date()): string {
  if (!iso) return '—'
  const t = new Date(iso).getTime()
  const diff = (t - now.getTime()) / 1000
  const abs = Math.abs(diff)
  if (abs < 1) return 'now'
  const fmt = fmtRelativeDuration(abs)
  return diff < 0 ? `${fmt} ago` : `in ${fmt}`
}

/** fmtRelativeDuration is fmtDuration with the tail lopped off: precision
 *  shrinks as the magnitude grows, because that is how people read elapsed
 *  time. Exported for the tests that pin the boundaries. */
export function fmtRelativeDuration(totalSeconds: number): string {
  const s = Math.max(0, Math.floor(totalSeconds))
  const d = Math.floor(s / 86400)
  const h = Math.floor((s % 86400) / 3600)
  const m = Math.floor((s % 3600) / 60)
  const sec = s % 60
  if (d > 0) return h > 0 ? `${d}d ${h}h` : `${d}d`
  if (h > 0) return m > 0 ? `${h}h ${m}m` : `${h}h`
  if (m > 0) return `${m}m`
  return `${sec}s`
}

export function fmtInterval(seconds: number): string {
  if (seconds % 3600 === 0) {
    const h = seconds / 3600
    return h === 1 ? 'every hour' : `every ${h}h`
  }
  if (seconds % 60 === 0) {
    const m = seconds / 60
    return m === 1 ? 'every minute' : `every ${m}m`
  }
  return `every ${seconds}s`
}

// ---- Phase 3: automation ----

export interface CalendarEntry {
  date: string
  kind: string
  mediaItemId: number
  title: string
  detail: string
  hasFile: boolean
  // Everything below is optional on the wire (ADR 0016). The server may be
  // older than this build — plurx and the native app ship separately — so
  // every consumer here treats absent as "unknown" and renders without it.
  tmdbId?: number
  imdbId?: string
  posterPath?: string
  /** Exact UTC instant, episodes with a known broadcast slot only. Absent
   *  means the schedule is unknown, NOT midnight. */
  airDateUtc?: string
  network?: string
  seasonNumber?: number
  episodeNumber?: number
  episodeTitle?: string
  runtime?: number
  monitored?: boolean
}

export interface WantedItem {
  wantableId: string
  mediaItemId: number
  title: string
  detail: string
  missing: boolean
  current: string
  copy: string // media-copy label; '' = the primary
	copyId: number
	reason: 'missing' | 'upgrade'
	kind: MediaKind
	season?: number
	episode?: number
}

export type WantedReason = 'missing' | 'upgrade'
export type WantedSearchScope =
  | { scope: 'all' }
  | { scope: 'reason'; reason: WantedReason }
  | { scope: 'group'; mediaItemId: number; reason?: WantedReason }
  | { scope: 'target'; wantableId: string }

export type WantedSearchRequest = WantedSearchScope & { targetDelayMs?: number; requestId?: string }

export interface WantedSearchRun {
  runId: string
  scope: WantedSearchScope
  scopeLabel: string
  status: 'queued' | 'running' | 'completed' | 'failed' | 'interrupted' | 'cancelled'
  createdAt: string
  startedAt?: string
  finishedAt?: string
  cancelRequestedAt?: string
  targetDelayMs: number
  selected: number
  processed: number
  searched: number
  skipped: number
  failed: number
  grabbed: number
  error?: string
  waiting?: string
}

export interface WantedSearchResult {
  ordinal: number
  wantableId: string
  label: string
  state: 'searched' | 'skipped' | 'failed'
  skipped?: 'unmonitored' | 'downloading' | 'no_longer_wanted' | 'reason_changed' | 'regrab_capped' | 'cancelled' | 'queued' | 'indexers_unavailable'
  seen: number
  matched: number
  accepted: number
  grabbed?: string
  error?: string
  finishedAt: string
}

export interface WantedSearchResultsPage {
  items: WantedSearchResult[]
  limit: number
  offset: number
}

export interface BlocklistEntry {
  id: number
  mediaItemId: number
  releaseTitle: string
  indexer: string
  reason: string
  createdAt: string
}

export const getCalendar = (start: string, end: string) =>
  get<CalendarEntry[]>(`/calendar?start=${start}&end=${end}`)
export const getWanted = () => get<WantedItem[]>('/wanted')
export const getWantedSearches = () => get<{ items: WantedSearchRun[] }>('/wanted/searches')
export const createWantedSearch = (request: WantedSearchRequest) =>
  send<WantedSearchRun>('POST', '/wanted/searches', request)
export const getWantedSearch = (runId: string) =>
  get<WantedSearchRun>(`/wanted/searches/${encodeURIComponent(runId)}`)
export const cancelWantedSearch = (runId: string) =>
  send<WantedSearchRun>('POST', `/wanted/searches/${encodeURIComponent(runId)}/cancel`)
export const getWantedSearchResults = (runId: string, limit = 100, offset = 0) =>
  get<WantedSearchResultsPage>(`/wanted/searches/${encodeURIComponent(runId)}/results?limit=${limit}&offset=${offset}`)
export const getBlocklist = () => get<BlocklistEntry[]>('/blocklist')
export const removeBlocklistEntry = (id: number) => send('DELETE', `/blocklist/${id}`)

export type NotifierType = 'webhook' | 'discord' | 'plex' | 'jellyfin' | 'plurx'

export interface NotifierInput {
  type: NotifierType
  name: string
  settings?: Record<string, string>
  onGrab?: boolean
  onImport?: boolean
  onFailed?: boolean
  onHealth?: boolean
  enabled?: boolean
}

export interface Notifier extends NotifierInput {
  id: number
  /** What the far side's Test said it supports (Cinema: removed_paths). Advisory. */
  features?: string[]
  /** When features were last read, Unix ms; absent = never. */
  featuresReadAt?: number
}

export interface BackupInfo {
  name: string
  sizeBytes: number
  createdAt: string
}

export const getNotifiers = () => get<Notifier[]>('/notifiers')
export const addNotifier = (n: NotifierInput) => send<Notifier>('POST', '/notifiers', n)
// A pass may still have something to say — e.g. that checking the library
// paths needs a newer Cinema.
export interface NotifierTestResult {
  message?: string
}
export const testNotifier = (n: NotifierInput) =>
  send<NotifierTestResult | undefined>('POST', '/notifiers/test', n)
// The SAVED config, not the typed one — those diverge the moment anyone edits.
export const testNotifierByID = (id: number) =>
  send<NotifierTestResult | undefined>('POST', `/notifiers/${id}/test`)

// testPassed is the line a passing Test shows.
export const testPassed = (r: NotifierTestResult | undefined) =>
  r?.message ? `✓ ${r.message}` : '✓ delivered'

export const deleteNotifier = (id: number) => send('DELETE', `/notifiers/${id}`)
export const updateNotifier = (id: number, n: NotifierInput) =>
  send<Notifier>('PUT', `/notifiers/${id}`, n)

// One queued notification attempt. Media-server notifications are retried,
// so "did it arrive?" has an answer that outlives the log buffer.
export interface Delivery {
  id: number
  notifierId: number
  downloadId?: number
  event: string
  attempts: number
  lastError?: string
  /** What the far side answered, e.g. "scanned → plurx item 1201". */
  result?: string
  status: 'pending' | 'ok' | 'failed'
  nextAt?: number
  createdAt: number
  updatedAt: number
  // A sub-delivery (Cinema): one directory of one import, read back until
  // Cinema reports every expected file placed (pipeline contract v2 §4).
  directory?: string
  publicationId?: number
  /** The suffix of the request key; advances when a fresh scan is needed. */
  attempt?: number
  requestKey?: string
  remoteRequestId?: string
  remoteState?: string
  /** What Cinema says a queued request is waiting on, e.g. full_scan:3. */
  waitingOn?: string
  /** When Cinema reported every expected file placed (epoch ms). */
  visibleAt?: number
  itemIds?: number[]
  expectedFiles?: { path: string; bytes: number; mtimeNs: number }[]
  /** Still not visible half an hour after the import; never given up on. */
  warning?: boolean
}

export const getDeliveries = (id: number) => get<Delivery[]>(`/notifiers/${id}/deliveries`)

// Put one failed delivery back on the queue, due now, with a fresh attempt
// schedule. 404 for a row that is not failed: pending is already going to be
// tried, delivered has nothing to retry.
export const retryDelivery = (id: number, deliveryId: number) =>
  send<Delivery>('POST', `/notifiers/${id}/deliveries/${deliveryId}/retry`)

// Every failed delivery of the notifier at once — the answer to a media
// server that refused work for a day and left a column of failed rows.
export const retryFailedDeliveries = (id: number) =>
  send<{ requeued: number }>('POST', `/notifiers/${id}/deliveries/retry`)

// One remote application and whether it is talking back.
export interface Connection {
  name: string
  kind: 'downloadclient' | 'mediaserver' | 'inbound'
  type: string
  url?: string
  /** live = a push stream is open · polling = answering, on the 30s poll ·
   *  degraded = answering but not working · unreachable = not answering ·
   *  unprobed = configured, but has no side-effect-free test. */
  state: 'live' | 'polling' | 'degraded' | 'unreachable' | 'unprobed' | 'calling' | 'quiet'
  version?: string
  lastContact?: number
  lastEventSeq?: number
  detail?: string
}

export interface Connections {
  checkedAt?: number
  connections: Connection[]
}

/**
 * Every stage one job passes through, in pipeline order.
 *
 * The post-processing names are the download client's own spellings, carried
 * through rather than translated — nzbd does that work and owns those words.
 * They are turned into human labels at the point of render and nowhere else.
 */
export type Stage =
  | 'downloading'
  | 'par_rename'
  | 'par_verify'
  | 'par_repair'
  | 'rar_rename'
  | 'unpack'
  | 'cleanup'
  | 'move'
  | 'post_unpack_rename'
  | 'publication_verify'
  | 'script'
  | 'importing'
  | 'notifying'
  | 'publication_cleanup'

export interface Transfer {
  downloadId: number
  transfer?: string
  title: string
  stage: Stage
  peer?: string
  outbound: boolean
  startedAt: string
  /** Absent when the stage cannot measure itself — which is not the same as 0%. */
  bytes?: number
  total?: number
  bytesPerSecond?: number
  detail?: string
}

export const getTransfers = () => get<Transfer[]>('/system/transfers')

export const getConnections = () => get<Connections>('/system/connections')

/** One seam between Runner, Curator and Cinema (GET /system/pipeline). */
export interface PipelineTiming {
  kind: 'failure_to_next_grab' | 'runner_done_to_import' | 'import_to_cinema_visible'
  /** Timings that finished inside the window. */
  samples: number
  /** Started inside the window and not finished; never folded into p50/p95. */
  waiting: number
  p50Seconds?: number
  p95Seconds?: number
}

export interface PipelineSummary {
  issues?: { id: number; kind: string; title: string; reason: string }[]
  windowHours: number
  /** Downloads older than their state's allowance (the pipeline:overdue check). */
  overdueRows: number
  /** Publications the environment is holding (they wait; each row says why). */
  heldPublications: number
  timings: PipelineTiming[]
}

export const getPipeline = () => get<PipelineSummary>('/system/pipeline')

const PIPELINE_TITLE: Record<PipelineTiming['kind'], string> = {
  failure_to_next_grab: 'Failure to next grab',
  runner_done_to_import: 'Download done to imported',
  import_to_cinema_visible: 'Imported to visible in Cinema',
}

/** What one System tile shows. */
export function pipelineTile(t: PipelineTiming): {
  title: string
  value: string
  detail: string
} {
  const title = PIPELINE_TITLE[t.kind] ?? t.kind
  const waiting = t.waiting > 0 ? `${t.waiting} waiting` : 'none waiting'
  if (t.samples === 0 || t.p50Seconds === undefined || t.p95Seconds === undefined) {
    return { title, value: 'no data yet', detail: waiting }
  }
  const secs = (v: number) => (v < 1 ? '<1s' : fmtDuration(v))
  return {
    title,
    value: `p50 ${secs(t.p50Seconds)} · p95 ${secs(t.p95Seconds)}`,
    detail: `${t.samples} in last 24 h · ${waiting}`,
  }
}
export const getBackups = () => get<BackupInfo[]>('/system/backups')

// ---- Phase 5: depth ----

export interface CustomFormat {
  id: number
  name: string
  pattern: string
  score?: number
}

export interface ImportList {
  id: number
  name: string
  type: 'tmdb-popular' | 'tmdb-top' | 'trakt-list'
  config?: Record<string, string>
  kind?: MediaKind
  rootFolderId?: number
  qualityProfileId?: number
  monitored?: boolean
  enabled?: boolean
}

export const getCustomFormats = () => get<CustomFormat[]>('/customformats')
export const addCustomFormat = (f: Omit<CustomFormat, 'id'>) =>
  send<CustomFormat>('POST', '/customformats', f)
export const deleteCustomFormat = (id: number) => send('DELETE', `/customformats/${id}`)
export const getImportLists = () => get<ImportList[]>('/importlists')
export const addImportList = (l: Omit<ImportList, 'id'>) =>
  send<ImportList>('POST', '/importlists', l)
export const deleteImportList = (id: number) => send('DELETE', `/importlists/${id}`)
export const bulkEditLibrary = (req: {
  ids: number[]
  monitored?: boolean
  qualityProfileId?: number
}) => send<{ updated: number; failed?: { id: number; code: string; reason: string }[] }>('POST', '/library/bulk', req)
export const login = (username: string, password: string) =>
  send('POST', '/auth/login', { username, password })
export const logout = (principal?:string) => send('POST', '/auth/logout',undefined,principal)

// composeHostPort joins a host (bare, or with scheme/path) with a port,
// unless the host already carries one. The download-client form uses it to
// offer a separate, default-prefilled port box.
export function composeHostPort(host: string, port: string): string {
  let h = host.trim()
  const p = port.trim()
  if (!h || !p) return h
  let scheme = ''
  const si = h.indexOf('://')
  if (si >= 0) {
    scheme = h.slice(0, si + 3)
    h = h.slice(si + 3)
  }
  const slash = h.indexOf('/')
  const hostPart = slash >= 0 ? h.slice(0, slash) : h
  const rest = slash >= 0 ? h.slice(slash) : ''
  if (hostPart.includes(':')) return scheme + h // port already present
  return `${scheme}${hostPart}:${p}${rest}`
}

export type OpenSearchAskedBy = 'you' | 'automatic' | 'backlog' | 'retry'
export type OpenSearchState = 'comparing' | 'waiting' | 'queued'

/** A season search (comparison) that is queued or running. */
export interface OpenSearch {
  jobId: number
  mediaItemId: number
  title: string
  copyId: number
  season: number
  askedBy: OpenSearchAskedBy
  state: OpenSearchState
  position?: number
  /** Stable code for why it is waiting; empty while comparing. */
  reason: string
  /** The reason in the panel's words. */
  detail: string
  indexer?: string
  answered: number
  indexers: number
  releases: number
  /** Unix ms it next tries. */
  nextAt?: number
  /** Unix ms the search started. */
  since?: number
}

export interface OpenSearchList {
  searches: OpenSearch[]
}

export interface AutoSearchTarget {
  wantableId: string
  label: string
  skipped?: 'unmonitored' | 'downloading' | 'no_longer_wanted' | 'reason_changed' | 'regrab_capped' | 'cancelled' | 'queued' | 'compared_recently'
  seen: number
  matched: number
  accepted: number
  grabbed?: string
  error?: string
  // Indexers that could not be fully searched, as "name: reason".
  incomplete?: string[]
  /** The season's open search, when it has one. */
  search?: OpenSearch
  /** The season search was already open before this press. */
  alreadyOpen?: boolean
}

export interface AutoSearchResult {
  grabbed: number
  targets: AutoSearchTarget[]
}

export const getOpenSearches = () => get<OpenSearchList>('/acquisition/searches')
export const autoSearchItem = (id: number) =>
  send<AutoSearchResult>('POST', `/library/${id}/autosearch`)
export const refreshLibraryItem = (id: number, match?: { previousTmdbId: number; tmdbId: number }) =>
  send<MediaItemDetail>('POST', `/library/${id}/refresh`, match)
export const addMediaCopy = (id: number, req: MediaCopyInput) =>
  send<MediaItemDetail>('POST', `/library/${id}/copies`, req)
export const updateMediaCopy = (
  id: number,
  copyId: number,
  req: { name?: string; qualityProfileId?: number; monitored?: boolean },
) => send<MediaItemDetail>('PATCH', `/library/${id}/copies/${copyId}`, req)
export const deleteMediaCopy = (id: number, copyId: number) =>
  send<MediaItemDetail>('DELETE', `/library/${id}/copies/${copyId}`)
export const setSeasonMonitored = (id: number, season: number, monitored: boolean) =>
  send<MediaItemDetail>('PATCH', `/library/${id}/seasons/${season}`, { monitored })
export const setEpisodeMonitored = (id: number, episodeId: number, monitored: boolean) =>
  send<MediaItemDetail>('PATCH', `/library/${id}/episodes/${episodeId}`, { monitored })
export const updateLibraryItem = (id: number, req: UpdateMediaItemRequest) =>
  send<MediaItemDetail>('PATCH', `/library/${id}`, req)

// States that mean a download for the item is in flight right now.
export const ACTIVE_DOWNLOAD_STATES = [
  'grabbed',
  'downloading',
  'downloaded',
  'awaiting_import',
  'importing',
]

// fmtRating renders a provider-scale rating for display: TMDB rates /10,
// Open Library rates books /5.
export function fmtRating(kind: MediaKind, rating: number): string {
  return kind === 'book' ? `${rating.toFixed(1)}/5` : rating.toFixed(1)
}

// completeness reduces an item's have/want file state to a pill: green =
// everything wanted is on disk, yellow = partial, red = nothing, gray =
// nothing wanted (unaired / no episodes).
export function completeness(
  kind: MediaKind,
  episodeFileCount: number,
  episodeCount: number,
  fileCount: number,
): { have: number; total: number; cls: string } {
  const total = kind === 'series' ? episodeCount : 1
  const have = kind === 'series' ? episodeFileCount : fileCount > 0 ? 1 : 0
  let cls = 'pill-neutral'
  if (total > 0) {
    cls = have >= total ? 'pill-ok' : have > 0 ? 'pill-warning' : 'pill-error'
  }
  return { have, total, cls }
}

export const getMetadataPreview = (query: string) => get<MetadataPreview>(`/metadata/preview?${query}`)

export interface RecoverySettings { enabled: boolean; local_root: string; remote_root: string; consumer_token?: string; credential_configured?: boolean }
export interface RecoveryFile { id: string; path: string; bytes: number; sha256: string }
export interface RunnerRecovery { id: string; client_id: number; state: string; files: RecoveryFile[]; error?: string; manifest_digest: string; installation: string; source?: string; consumer?: string; created_at?: number; updated_at?: number }
export interface RecoveryRequest { preview_id?: string; episode_targets?: Record<string, { season: number; episodes: number[] }>;  client_id: number; recovery_id: string; media_item_id: number; copy_id: number; file_ids: string[]; target_generation: string; accept_unverified: boolean }
export interface RecoveryPreview { request: RecoveryRequest; recovery: RunnerRecovery; target: string; copy_bytes: number; files: (RecoveryFile & { usable: boolean; reason: string; destination: string; existing: string[]; season: number; episodes: number[] })[] }
export interface RecoveryImport { id: string; state: string; error?: string; current_file?: string; copied_bytes?: number; total_bytes?: number }
export const getRecoverySettings = () => get<{ settings: RecoverySettings; advisory: Record<string, unknown> }>('/import/recovery/settings')
export const putRecoverySettings = (body: RecoverySettings) => send('PUT', '/import/recovery/settings', body)
export const getRecoveries = () => get<RunnerRecovery[]>('/import/recovery')
export const previewRecovery = (body: RecoveryRequest) => send<RecoveryPreviewTask>('POST', '/import/recovery/preview', body)
export const queueRecovery = (body: RecoveryRequest) => send<RecoveryImport>('POST', '/import/recovery', body)
export const getRecoveryImport = (id: string) => get<RecoveryImport>('/import/recovery/' + encodeURIComponent(id))

export const getRecoveryImports = () => get<RecoveryImport[]>('/import/recovery/jobs')
export const cancelRecoveryImport = (id: string) => send('POST', '/import/recovery/' + encodeURIComponent(id) + '/cancel')

export interface RecoveryPreviewTask { id: string; state: string; preview?: RecoveryPreview; error?: string }
export const getRecoveryPreview = (id: string) => get<RecoveryPreviewTask>('/import/recovery/previews/' + encodeURIComponent(id))

export interface CompletedReceipt {
  archived?: boolean
  downloadId: number
  mediaItemId?: number
  copyId?: number
  path: string
  clientId: number
  title: string
  state: string
  protocol: string
  payloadRemoved: boolean
  live: boolean
  legacyReview?: boolean
  deliveryManaged?: boolean
}
export interface CompletedEntry {
  fingerprint: string
  path: string
  bytes: number
  files: number
  status: string
  reason: string
  legacyReview?: boolean
  deliveryManaged?: boolean
  wholeDeletable?: boolean
  reviewFiles?: CompletedReviewFile[]
  receipts: CompletedReceipt[]
}
export interface CompletedReviewFile {
  path: string
  sizeBytes: number
  modifiedAt: string
  mode: string
  snapshotIdentity: string
}
export interface CompletedRoot {
  freeBytes?: number
  totalBytes?: number
  storageIdentity?: string
  observedStorageIdentity?: string
  path: string
  checkedAt: string
  lastCompleteAt: string
  error: string
  entries: CompletedEntry[]
  bytes: number
}
export interface CompletedInventory {
  roots: CompletedRoot[]
  bytes: number
  attention: number
}
export const getCompletedInventory = () => get<CompletedInventory>('/downloads/inventory')

export interface DeliveryLifecycleFile {
  path: string
  sizeBytes: number
  sha256: string
}
export interface DeliverySourceFileOutcome {
  sourcePath: string
  publicationPath?: string | null
  classification: string
  outcome: string
  reason: string
  repairDependency?: boolean
  sourceCleanupStatus: string
}
export interface RunnerSourceCleanupTrace {
  status?: string
  attempts?: number
  startedAt?: number | null
  lastAttemptAt?: number | null
  completedAt?: number | null
  nextRetryAt?: number | null
  blockedSince?: number | null
  error?: string | null
  warning?: boolean | string | null
  attemptHistory?: Array<{ attempt: number; startedAtMs: number; endedAtMs?: number | null; workMs?: number | null; waitMs: number; outcome: string; error?: string | null }>
  [key: string]: unknown
}
export interface CuratorDeliveryFileOutcome {
  path: string
  sizeBytes: number
  sha256: string
  disposition: string
  cleanupState: string
  reason: string
  cleanupError?: string
  cleanupAttempts: number
  cleanupBlockedSince?: string
  cleanupNextAttemptAt?: string
  libraryPath?: string
}
export interface RunnerLifecycleInterval {
 stage: string; nodeId: string; clockDomain: string; startUnixMs: number; endUnixMs?: number
 startMonotonicMs?: number; endMonotonicMs?: number; durationMs?: number
 state: 'completed' | 'interrupted' | 'running' | 'unknown'; observations?: number
}
export interface RunnerLifecycleTiming { version: number; intervals: RunnerLifecycleInterval[]; omittedIntervals?: Record<string, number> }
export interface RunnerStages { nodeId: string; clockDomain: string; spans: Array<{ stage: string; started_at_unix: number; ms?: number }> }
export interface RunnerSourceCopy { id: string; ownerNode: string; status: string; error?: string; attempts: number; nextRetryAt?: number }
export interface DeliveryLifecycleReceipt {
  ownedByClientId?: number
  lifecycleTiming?: RunnerLifecycleTiming
  runnerStages?: RunnerStages
  sourceCopies?: RunnerSourceCopy[]
  receiptId: number
  clientId: number
  downloadId: number
  generationKey?: string
  mediaItemId?: number
  copyId?: number
  deliveryId: string
  publicationGeneration: string
  manifestDigest: string
  runnerInstanceId?: string
  jobId?: string
  requestToken?: string
  publicationPath?: string
  mappedPath?: string
  readyAt: string
  terminalOutcome: string
  failureStage?: string
  failureCause?: string
  keepSourceOnFailure: boolean
  state: string
  acceptance: string
  consumerReceiptId?: string
  attempts: number
  attemptHistory: Array<{ id: number; stage: string; attempt: number; startedAt: string; finishedAt?: string; result: string; error?: string }>
  blockedSince?: string
  nextAttemptAt?: string
  error?: string
  manifestFiles: DeliveryLifecycleFile[]
  sourceFileOutcomes?: DeliverySourceFileOutcome[]
  sourceCleanup?: RunnerSourceCleanupTrace | null
  sourceCleanupAttempts: number
  sourceCleanupBlockedSince?: string
  sourceCleanupNextAttemptAt?: string
  sourceCleanupError?: string
  directoryCleanupState: string
  directoryCleanupAttempts: number
  directoryCleanupBlockedSince?: string
  directoryCleanupNextAttemptAt?: string
  directoryCleanupError?: string
  curatorFiles: CuratorDeliveryFileOutcome[]
}
export interface DeliveryLifecyclePage { items: DeliveryLifecycleReceipt[]; nextBeforeId?: number }
export const getDeliveryLifecycle = (beforeId?: number, limit = 50, downloadId?: number) => {
  const params = new URLSearchParams({ limit: String(limit) })
  if (beforeId) params.set('beforeId', String(beforeId))
  if (downloadId) params.set('downloadId', String(downloadId))
  return get<DeliveryLifecyclePage>(`/downloads/deliveries?${params}`)
}
export const getDeliveryLifecycleReceipt = (receiptId: number) =>
  get<DeliveryLifecycleReceipt>(`/downloads/deliveries/${receiptId}`)
export const retryDeliveryHandoff = (receiptId: number) =>
  send('POST', `/downloads/deliveries/${receiptId}/retry-handoff`)
export const retryRunnerDeliveryCleanup = (receiptId: number) =>
  send('POST', `/downloads/deliveries/${receiptId}/retry-runner-cleanup`)
export const retryCuratorDeliveryCleanup = (receiptId: number) =>
  send('POST', `/downloads/deliveries/${receiptId}/retry-curator-cleanup`)
export const queueDeliveryImport = (receiptId: number, paths: string[]) =>
  send('POST', `/downloads/deliveries/${receiptId}/import`, { paths })

export const deleteCompletedEntry = (path: string, fingerprint: string, files?: CompletedFileSelection[], reviewLegacy = false) =>
  send('DELETE', '/downloads/inventory/entry', { path, fingerprint, ...(files ? { files } : {}), ...(reviewLegacy ? { reviewLegacy: true } : {}) })

export interface CompletedFileSelection { path: string; snapshotIdentity: string }

export interface SeasonSelection {
 version: number
 trigger: string
 target: string
 partial: boolean
 reason: string
 titles: Record<string,string>
 importAllowlists: Record<string,number[]>
 plan: { Releases: string[]; Unserved: number[]; Cost: { ZeroSeedTorrents:number; UnknownSizes:number; KnownBytes:number; UnknownSeedTorrents:number; RedundantEpisodes:number; Transfers:number } }
 scopes: { IndexerID:number; EpisodeID:number; Complete:boolean; Reasons:string[]; Degraded:boolean }[]
}

export const resolvePublicationFile = (id: number, publicationId: number, path: string, action: PublicationFileAction) =>
  send<void>('POST', `/queue/${id}/publications/${publicationId}/files/resolve`, { path, action })

export interface PlaceRequest {
  mediaItemId: number
  copyId?: number
  files: { path: string; season?: number; episodes?: number[] }[]
}
/** Resolve's place for one or more files of a publication, in one import. */
export const placePublicationFiles = (id: number, publicationId: number, req: PlaceRequest) =>
  send<void>('POST', `/queue/${id}/publications/${publicationId}/files/place`, req)
/** One Activity row in any state (follows an import to its end). */
export const getQueueItem = (id: number) => get<QueueItem>(`/queue/${id}`)

export const setPublicationCleanup = (publicationId: number, action: 'pause' | 'resume') =>
  send<void>('POST', `/downloads/publications/${publicationId}/cleanup`, { action })

export const resolveQueueReservation = (id: number) => send<void>('POST', `/queue/${id}/resolve-reservation`, {acknowledgeDuplicateRisk:true})


export interface StorageChangeRequest { root: string; expectedIdentity: string; observedIdentity: string; reviewToken?: string }
export interface StorageChangeReview extends StorageChangeRequest { expectedDescription: string; observedDescription: string; existingPayloads: number; existingRequests: number; inFlightRequests: number; activeImports: number }
export const previewCompletedStorageChange = (request: StorageChangeRequest) => send<StorageChangeReview>('POST', '/downloads/inventory/storage-change/preview', request)
export const acceptCompletedStorageChange = (request: StorageChangeRequest) => send('POST', '/downloads/inventory/storage-change/accept', request)

/** Dedicated, server-paged import activity. History follows Activity retention. */
export type ImportCategory = 'active' | 'queued' | 'attention' | 'imported' | 'progress' | 'history'
export interface ImportActivityItem {
  download: QueueItem
  category: ImportCategory
  title: string
  kind: string
  destination: string
  updatedAt: string
}
export interface ImportActivityPage {
  items: ImportActivityItem[]
  counts: Record<'all' | ImportCategory, number>
  total: number
  hasMore: boolean
  retentionDays: number
}
export const getImportActivity = (filter: 'all' | ImportCategory, q: string, limit: number, offset: number) =>
  get<ImportActivityPage>(`/imports?${new URLSearchParams({ filter, q, limit: String(limit), offset: String(offset) })}`)

// Re-match (ADR 0027): move files to the right item or episode.
export interface RematchTarget {
  itemId?: number
  kind?: MediaKind
  tmdbId?: number
  tvdbId?: number
  imdbId?: string
  olid?: string
  hydrationSource?: string
}
export interface RematchChoice { fileId: number; season?: number; episodes?: number[]; leave?: boolean }
export interface RematchRequest {
  target: RematchTarget
  copyId?: number
  /** Move to… these files; absent = every file (Re-match…). */
  fileIds?: number[]
  choices?: RematchChoice[]
  blocklist?: boolean
  requestId?: string
  sourceRevision?: number
  targetRevision?: number
  fingerprint?: string
}
export interface RematchMove {
  fileId: number
  from: string
  to?: string
  season: number
  episodes: number[]
  label?: string
  mode?: 'rename' | 'copy' | 'relink'
  bytes: number
  quality?: string
  sidecars?: { from: string; to: string }[]
  note?: string
  /** What happens to a file the target already has (import's rule). */
  action?: 'new' | 'replace' | 'beside'
  existing?: string
  reason?: string
  replaces?: { fileId: number; path: string; quality?: string }[]
  /** Why it is left out: it stays on disk and leaves the library. */
  problem?: string
  needsPick?: boolean
  /** Left out by the person: it leaves the library (stays on disk). */
  leave?: boolean
}
export interface RematchBlocked { reason: string; ref: string; itemId: number; message: string; retry: boolean }
export interface RematchItemRef { id: number; kind: string; title: string; year?: number; inLibrary: boolean; folder?: string; folderChosen?: boolean }
export interface RematchPreview {
  source: RematchItemRef
  target: RematchItemRef
  targetCopyId?: number
  moves: RematchMove[]
  leftOut: RematchMove[]
  sourceOutcome: 'stays' | 'removed'
  sourceReason: string
  blocklist: { fileId: number; release: string; indexer?: string }[]
  blocklistOn: boolean
  blocklistNote?: string
  cinema?: string
  episodes?: { season: number; episode: number; title?: string; hasFile: boolean }[]
  copies?: { id: number; name: string; bookType?: string }[]
  blocked?: RematchBlocked
  sourceRevision: number
  targetRevision: number
  fingerprint: string
  /** leftOut lines that need a choice; Move refuses while it is not 0. */
  unresolved: number
  summary: string
}
export type RematchState = 'planned' | 'moving' | 'moved' | 'committed' | 'complete' | 'cancel_pending' | 'cancelled' | 'failed'
export interface RematchResult {
  moved?: { from: string; to: string; episodes?: number[]; mode: string }[]
  leftOut?: string[]
  failed?: { from: string; to: string }[]
  blocklisted?: { release: string }[]
  sourceRemoved?: boolean
  leftBehind?: string[]
  cinemaNote?: string
}
export interface RematchOperation {
  operationId: string
  requestId: string
  state: RematchState
  sourceItemId: number
  targetItemId: number
  result?: RematchResult
  bytesDone: number
  bytesTotal: number
  lastError?: string
  cinema?: { directory: string; status: string; result?: string; lastError?: string; visibleAt?: number }[]
}
export const previewRematch = (itemId: number, req: RematchRequest) =>
  send<RematchPreview>('POST', `/library/${itemId}/rematch/preview`, req)
export const startRematch = (itemId: number, req: RematchRequest) =>
  send<RematchOperation>('POST', `/library/${itemId}/rematch`, req)
/** The open Re-match for an item; undefined when there is none (204). */
export const getLibraryRematch = (itemId: number) => send<RematchOperation | undefined>('GET', `/library/${itemId}/rematch`).then((op) => op ?? null)
export const getRematch = (operationId: string) => get<RematchOperation>(`/rematch/${encodeURIComponent(operationId)}`)
export const dismissRematch = (operationId: string) => send<void>('POST', `/rematch/${encodeURIComponent(operationId)}/dismiss`)
export const cancelRematch = (operationId: string) => send<void>('POST', `/rematch/${encodeURIComponent(operationId)}/cancel`)
// Offload (ADR 0028): free the space, keep the title.
export type OffloadScope = 'item' | 'season' | 'episode'
export type OffloadState = 'queued' | 'needs_review' | 'deleting' | 'waiting' | 'retrying' | 'stopping' | 'complete' | 'cancelled' | 'failed'
export interface OffloadRequest {
  scope: OffloadScope
  season?: number
  episodeId?: number
  requestId?: string
  fingerprint?: string
}
export interface OffloadFile { path: string; kind: 'media' | 'sidecar'; bytes: number; shared?: boolean; episodes?: string[] }
export interface OffloadBlocked { reason: string; ref?: string; message: string; retry: boolean }
export interface OffloadPreview {
  item: { id: number; kind: string; title: string; year?: number }
  scope: OffloadScope
  label: string
  files: OffloadFile[]
  bytes: number
  freed: number
  /** Library volume free bytes before and after; -1 = unknown. */
  freeBefore: number
  freeAfter: number
  root?: string
  episodes?: string[]
  /** Episodes the request did not name but a multi-episode file takes with it. */
  widened?: string[]
  cinema?: string
  /** Cinema will drop the title and its watch history (it does not advertise offload). Advisory. */
  cinemaWarning?: boolean
  blocked?: OffloadBlocked
  fingerprint: string
  summary: string
}
export interface OffloadOperation {
  operationId: string
  requestId: string
  state: OffloadState
  itemId: number
  scope: OffloadScope
  season?: number
  episodeId?: number
  label?: string
  filesTotal: number
  filesDone: number
  failed?: string[]
  bytesTotal: number
  bytesFreed: number
  lastError?: string
  stoppable: boolean
  cinemaLine?: string
  cinema?: { directory: string; status: string; result?: string; lastError?: string; visibleAt?: number }[]
}
export interface ReacquireResult { mediaItemId: number; state: 'searching' | 'downloading' | 'importing' | 'on_disk' | 'not_offloaded' | 'offloading' | 'offloaded'; cleared: boolean; message?: string }
export const previewOffload = (itemId: number, req: OffloadRequest) =>
  send<OffloadPreview>('POST', `/library/${itemId}/offload/preview`, req)
export const startOffload = (itemId: number, req: OffloadRequest) =>
  send<OffloadOperation>('POST', `/library/${itemId}/offload`, req)
/** The open (or newest undismissed) Offload for an item; null when there is none (204). */
export const getLibraryOffload = (itemId: number) => send<OffloadOperation | undefined>('GET', `/library/${itemId}/offload`).then((op) => op ?? null)
export const listLibraryOffloads = (itemId: number) => get<OffloadOperation[]>(`/library/${itemId}/offload/operations`)
export const getOffload = (operationId: string) => get<OffloadOperation>(`/offload/${encodeURIComponent(operationId)}`)
export const cancelOffload = (operationId: string) => send<void>('POST', `/offload/${encodeURIComponent(operationId)}/cancel`)
export const dismissOffload = (operationId: string) => send<void>('POST', `/offload/${encodeURIComponent(operationId)}/dismiss`)
export const reacquire = (itemId: number, req: OffloadRequest) => send<ReacquireResult>('POST', `/library/${itemId}/reacquire`, req)
export const OFFLOAD_RUNNING = new Set<OffloadState>(['queued', 'deleting', 'waiting', 'retrying', 'stopping'])

// ---- item status panel (0.46.0) ----

export type StatusState = 'done' | 'active' | 'waiting' | 'failed' | 'todo'
export type StatusStageKey = 'searched' | 'downloading' | 'processed' | 'moved' | 'cinema_notified' | 'in_cinema'
export type StatusAction =
  | 'search'
  | 'interactive_search'
  | 'open_activity'
  | 'cancel_download'
  | 'retry_import'
  | 'resend_cinema'
  | 'confirm_cinema'

export interface StatusStage {
  key: StatusStageKey
  state: StatusState
  at?: number
  detail?: string
  /** Unix ms a waiting stage next tries. */
  nextAt?: number
  actions?: StatusAction[]
}

export interface StatusDownload {
  id: number
  release: string
  indexer?: string
  state: string
  bytes: number
  total: number
  progress: number
  rateBps?: number
  etaSeconds?: number
  stage?: string
  stageSince?: number
  episodes?: number
}

export interface StatusCinema {
  /** Cinema's lasting answers about files that left (a Re-match). */
  warnings?: string[]
  deliveryId: number
  notifierId: number
  status: string
  waitingOn?: string
  visibleAt?: number
  itemIds?: number[]
  error?: string
}

export interface StatusAttempt {
  downloadId: number
  release: string
  indexer?: string
  at: number
  outcome: string
  reason?: string
}

export interface StatusSeason {
  season: number
  episodes: number
  /** Every episode the metadata lists; 0 = announced with none yet. */
  known: number
  /** Aired, no file, not offloaded, and not selected: nothing will acquire these. */
  notMonitored: number
  inCinema: number
  onDisk: number
  active: boolean
  summary: string
  download?: StatusDownload
  search?: OpenSearch
}

/** Set only while a better file is still wanted; no `at` = none searched for
 *  since the file arrived. */
export interface StatusUpgradeCheck {
  at?: number
  detail?: string
}

export interface StatusEpisode {
  episodeId: number
  season: number
  episode: number
  title?: string
  wantableId: string
  summary: string
  at?: number
  inPack: boolean
  downloadId?: number
  cinema?: StatusCinema
  stages: StatusStage[]
  upgradeCheck?: StatusUpgradeCheck
}

export interface ItemStatus {
  mediaItemId: number
  kind: string
  generatedAt: number
  active: boolean
  done: boolean
  headline: { state: StatusState; title: string; detail?: string; at?: number; nextAt?: number }
  stages?: StatusStage[]
  download?: StatusDownload
  cinema?: StatusCinema
  attempts?: StatusAttempt[]
  seasons?: StatusSeason[]
  episodes?: StatusEpisode[]
  rematch?: StatusRematch
  offload?: StatusOffload
  upgradeCheck?: StatusUpgradeCheck
}
export interface StatusOffload {
  operationId: string
  state: OffloadState
  scope: OffloadScope
  label: string
  /** The stage in words; once over: "Offloaded <date> · <bytes> freed". */
  headline: string
  filesDone: number
  filesTotal: number
  bytesTotal: number
  bytesFreed: number
  failed?: string[]
  error?: string
  cinemaLine?: string
  cinema?: { directory: string; status: string; result?: string; lastError?: string; visibleAt?: number }[]
  ended: boolean
  stoppable: boolean
  finishedAt?: number
}
export interface StatusRematch {
  operationId: string
  state: 'planned' | 'moving' | 'moved' | 'committed' | 'cancel_pending' | 'complete' | 'cancelled' | 'failed'
  /** Over, but ended badly: shown for 24 h or until dismissed. */
  ended: boolean
  failedMoves?: { from: string; reason: string }[]
  role: 'source' | 'target'
  sourceItemId: number
  targetItemId: number
  sourceTitle: string
  targetTitle: string
  headline: string
  bytesDone: number
  bytesTotal: number
  filesDone: number
  filesTotal: number
  moves?: { from: string; to: string; state: string; bytes: number }[]
  cinema?: { directory: string; status: string; result?: string; lastError?: string; visibleAt?: number }[]
  cinemaLine?: string
  warnings?: string[]
  error?: string
  stoppable: boolean
}

export const getItemStatus = (id: number, season?: number) =>
  get<ItemStatus>(`/library/${id}/status${season === undefined ? '' : `?season=${season}`}`)
export const confirmItemInCinema = (id: number, episodeId?: number) =>
  send<{ queued: number }>('POST', `/library/${id}/status/confirm${episodeId ? `?episode=${episodeId}` : ''}`)

export const getActivity = (view: 'progress' | 'attention' | 'history', scope: 'all' | 'imports', q: string, limit: number, offset: number) =>
  get<ImportActivityPage>(`/activity?${new URLSearchParams({ view, scope, q, limit: String(limit), offset: String(offset) })}`)

export const getAvailability = (items: Pick<SearchResult, 'kind'|'tmdbId'|'tvdbId'|'imdbId'|'olid'>[]) => send<Availability[]>('POST', '/metadata/availability', items.map(item=>({kind:item.kind,tmdbId:item.tmdbId,...(item.tvdbId?{tvdbId:item.tvdbId}:{}),...(item.imdbId?{imdbId:item.imdbId}:{}),...(item.olid?{olid:item.olid}:{})})))
export const getLibraryDiscoverySeeds = (q='',offset=0) => get<LibrarySeedPage>(`/discover/library/seeds?q=${encodeURIComponent(q)}&offset=${offset}`)
export const getLibraryDiscoveryItems = (seed:SearchResult,shelf:'related'|'collection') => get<LibraryShelf>(`/discover/library/${seed.availability!.libraryItemId}/items?kind=${seed.kind}&tmdbId=${seed.tmdbId}&shelf=${shelf}`)

export interface LibraryVolumeReview {
 state:{rootId:number;path:string;expectedIdentity:string;generation:number;sharedRevision:number;libraryRevision:number;fileRecords:number;activeWork:number}
 observedIdentity:string
 empty:boolean
 blocker?:string
 fingerprint:string
}
export const previewLibraryVolume=(id:number)=>get<LibraryVolumeReview>(`/rootfolders/${id}/volume`)
export const confirmLibraryVolume=(id:number,fingerprint:string,acknowledged:boolean)=>send('POST',`/rootfolders/${id}/volume`,{fingerprint,acknowledged})

// Household clients use their own safe endpoints and never hydrate owner DTOs.
export interface LocalAccount {id:number;revision:number;username:string;displayName:string;role:'owner'|'member';status:'active'|'suspended';createdAt:string}
export interface AccountIdentity {accessRole:'owner'|'member';account:LocalAccount;method:'local'|'cinema'|'machine';machine:boolean}
export interface HouseholdTitle {kind:'movie'|'series';tmdbId:number;title:string;year:number;overview:string;posterPath:string;releaseDate?:string;seasons:{number:number;aired:number;unknownDates:number}[];availability:Availability}
export interface HouseholdRequest {id:number;revision:number;kind:'movie'|'series';tmdbId:number;scope:{episodes?:{season:number;episode:number}[]};title:string;year:number;posterPath:string;overview:string;state:'pending'|'approved'|'acquiring'|'fulfilled'|'declined'|'withdrawn'|'needs_review';publicNote:string;privateNote?:string;subscribed:boolean;subscriberCount:number;createdAt:string;updatedAt:string}
export const getSignInInfo=()=>get<{required:boolean;household:boolean;cinema:boolean}>('/auth/info')
export async function getCurrentAccount():Promise<AccountIdentity|null>{const response=await fetch('/api/v1/auth/me',{cache:'no-store'});if(response.status===401)return null;if(!response.ok)return parseError(response,'Account check unavailable');return response.json()}
export const getHouseholdRequests=(before=0,principal?:string)=>get<HouseholdRequest[]>(`/household/requests?before=${before}`,principal)
export const getHouseholdRequest=(id:number)=>get<HouseholdRequest>(`/household/requests/${id}`)
export const searchHouseholdCatalogue=(kind:'movie'|'series',q:string)=>get<HouseholdTitle[]>(`/household/catalogue?kind=${kind}&q=${encodeURIComponent(q)}`)
export const getHouseholdTitle=(kind:'movie'|'series',id:number)=>get<HouseholdTitle>(`/household/titles/${id}?kind=${kind}`)
export const submitHouseholdRequest=(kind:'movie'|'series',tmdbId:number,seasons:number[],principal?:string)=>send<HouseholdRequest>('POST','/household/requests',{kind,tmdbId,seasons},principal)
export const changeHouseholdSubscription=(id:number,withdraw:boolean,principal?:string)=>send<HouseholdRequest>('POST',`/household/requests/${id}/${withdraw?'withdraw':'join'}`,undefined,principal)
export const declineHouseholdRequest=(id:number,revision:number,publicNote:string,privateNote:string,principal?:string)=>send('POST',`/household/requests/${id}/decline`,{revision,publicNote,privateNote},principal)
export const saveHouseholdRequestNote=(id:number,note:string,principal?:string)=>send('PUT',`/household/requests/${id}/note`,{note},principal)
export const getHouseholdAccounts=(principal?:string)=>get<LocalAccount[]>('/household/accounts',principal)
export const updateOwnAccount=(revision:number,password:string,displayName:string,newPassword:string,principal?:string)=>send('PUT','/auth/account',{revision,password,displayName,newPassword},principal)
export const updateHouseholdAccount=(id:number,revision:number,password:string,role:string,status:string,principal?:string)=>send('PATCH',`/household/accounts/${id}`,{revision,password,role,status},principal)
export const createHouseholdInvitation=(password:string,principal?:string)=>send<{token:string;expiresAt:string}>('POST','/household/invitations',{password},principal)
export const acceptHouseholdInvitation=(token:string,username:string,displayName:string,password:string)=>send<LocalAccount>('POST','/auth/invitations/accept',{token,username,displayName,password})

export interface HouseholdReview {requestId:number;revision:number;title:string;scope:string;destination:string;rootId:number;profileId:number;profileName:string;present:number;missing:number;offloaded:number;checkedAt:string;fingerprint:string;newTitle:boolean}
export const reviewHouseholdRequest=(id:number,rootId=0,profileId=0,principal?:string)=>get<HouseholdReview>(`/household/requests/${id}/review?rootId=${rootId}&profileId=${profileId}`,principal)
export const approveHouseholdRequest=(id:number,rootId:number,profileId:number,fingerprint:string,privateNote:string,reacquire:boolean,principal?:string)=>send('POST',`/household/requests/${id}/approve`,{rootId,profileId,fingerprint,privateNote,reacquire},principal)

export interface CinemaConnectionInfo {configured:boolean;baseUrl?:string;issuer?:string;clientId?:string;redirect?:string}
export const getCinemaConnection=(principal?:string)=>get<CinemaConnectionInfo>('/auth/cinema/connection',principal)
export const saveCinemaConnection=(body:{password:string;baseUrl:string;clientId:string;clientSecret:string;redirect:string;disconnect?:boolean},principal?:string)=>send('PUT','/auth/cinema/connection',body,principal)
export const getCinemaLink=(principal?:string)=>get<{linked:boolean;issuer?:string}>('/auth/cinema/link',principal)
export const startCinemaLink=(password:string,principal?:string)=>send<{url:string}>('POST','/auth/cinema/link',{password},principal)
export const unlinkCinema=(password:string,principal?:string)=>send('DELETE','/auth/cinema/link',{password},principal)
export const startCinemaSignIn=()=>send<{url:string}>('POST','/auth/cinema/start')

export const getHouseholdSeeds=(q='',offset=0)=>get<{items:HouseholdTitle[];hasMore:boolean}>(`/household/discovery/seeds?q=${encodeURIComponent(q)}&offset=${offset}`)
export const getHouseholdShelf=(kind:'movie'|'series',tmdbId:number,shelf:'related'|'collection')=>get<{title:string;items:HouseholdTitle[]}>(`/household/discovery/shelf?kind=${kind}&tmdbId=${tmdbId}&shelf=${shelf}`)

// ---- Binge plans (ADR 0033): the owner's screens ----

export interface BingeEp { season: number; episode: number }
export type BingePlanState = 'pending_approval' | 'active' | 'caught_up' | 'dormant' | 'complete' | 'ended' | 'declined'
export type BingeMemberState = 'pending' | 'active' | 'paused' | 'left' | 'declined'
export interface BingeMember {
  id: number
  planId: number
  userId: string
  name: string
  fromSeason: number
  fromEpisode: number
  state: BingeMemberState
  /** requester | invitation | approved | request (a pending join) */
  joinedBy: string
  lastActivity: string
  next: BingeEp | null
  pausesAt: string | null
}
/** One regular episode's state, as binge_status gives it (contract §4.8). */
export interface BingeEpisode {
  season: number
  episode: number
  state: 'ready' | 'kept' | 'downloading' | 'offloaded' | 'searching' | 'waiting_space' | 'not_aired' | 'not_in_window' | string
  reason?: string
  progress?: number
  air_date?: string
  waiting_for?: string[]
}
export interface BingePlan {
  id: number
  mediaItemId: number
  tmdbId: number
  title: string
  state: BingePlanState
  waiting: string
  /** Cinema user ids the episode after the trail waits for (waiting: group). */
  waitingFor?: string[]
  requesterUserId: string
  requesterName: string
  invitations: number
  invitationsUsed: number
  rootFolderId: number
  profileId: number
  lookahead: number
  keepAfter: number
  pauseDays: number
  skipDays: number
  budgetBytes: number
  approvedBy?: string
  approvedAt: string
  dormantSince: string
  dormantPrompt: boolean
  acceptedAt: string
  addedShow: boolean
  endedAt: string
  endReason?: string
  endedBy?: string
  declinedReason?: string
  /** The owner turned binge on for the show: no requester, anyone in Cinema joins at once. */
  openJoin: boolean
  createdAt: string
  updatedAt: string
  members: BingeMember[] | null
  lead: BingeEp | null
  trail: BingeEp | null
  window: BingeEp[]
  budgetEstimate: number
  usageBytes: number
  reacquire: BingeEp[]
  /** An open plan's own read (and the list's complete plans) only. */
  episodes?: BingeEpisode[]
  holders: number
}
export interface BingeDefaults {
  mediaItemId: number
  rootFolderId: number
  profileId: number
  pauseDays: number
  lookahead: number
  keepAfter: number
  episodeBytes: number
  budgetEstimate: number
  /** With a pending plan's id: the owner-offloaded episodes approving re-acquires. */
  reacquire: BingeEp[]
  /** Without a plan id, for a show Curator has: every episode the owner offloaded, which joiners may bring back. */
  offloaded: BingeEp[]
}
export interface BingePolicy { rootFolderId?: number; profileId?: number; budgetBytes?: number; pauseDays?: number }
export interface BingeStart extends BingePolicy {
  tmdbId: number
}

export const listBingePlans = () => get<BingePlan[]>('/binge/plans')
export const getBingePlan = (id: number) => get<BingePlan>(`/binge/plans/${id}`)
export const getBingeDefaults = (tmdbId: number, profileId = 0, planId = 0) =>
  get<BingeDefaults>(`/binge/defaults?tmdbId=${tmdbId}${profileId > 0 ? `&profileId=${profileId}` : ''}${planId > 0 ? `&planId=${planId}` : ''}`)
export const createBingePlan = (body: BingeStart) => send<BingePlan>('POST', '/binge/plans', body)
export const approveBingePlan = (id: number, body: BingePolicy) => send<BingePlan>('POST', `/binge/plans/${id}/approve`, body)
export const declineBingePlan = (id: number, reason: string) => send<BingePlan>('POST', `/binge/plans/${id}/decline`, { reason })
export const endBingePlan = (id: number) => send<BingePlan>('POST', `/binge/plans/${id}/end`)
export const updateBingePlan = (id: number, patch: { pauseDays?: number; budgetBytes?: number }) =>
  send<BingePlan>('PATCH', `/binge/plans/${id}`, patch)
export const removeBingeMember = (id: number, memberId: number) =>
  send<BingePlan>('POST', `/binge/plans/${id}/members/${memberId}/remove`)
export const decideBingeMember = (id: number, memberId: number, approve: boolean) =>
  send<BingePlan>('POST', `/binge/plans/${id}/members/${memberId}/${approve ? 'approve' : 'decline'}`)
