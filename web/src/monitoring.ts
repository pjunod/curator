export type SeriesMonitorMode = 'all' | 'latest' | 'future' | 'new_seasons' | 'first_season' | 'none' | 'binge'

export const SERIES_MONITOR_MODES: { value: SeriesMonitorMode; label: string; description: string }[] = [
  { value: 'all', label: 'All episodes', description: 'Select all regular seasons and episodes, including future additions.' },
  { value: 'latest', label: 'Latest and future seasons', description: 'Select the latest season and seasons that follow it.' },
  { value: 'future', label: 'Future episodes', description: 'Select episodes airing today or later, including new seasons. Earlier episodes stay unselected.' },
  { value: 'new_seasons', label: 'New seasons', description: 'Select seasons that have not started airing yet and seasons announced later.' },
  { value: 'first_season', label: 'First season only', description: 'Select the first season. Later seasons arrive in the library unmonitored; tick them and search when you get there.' },
  { value: 'none', label: 'Manual selection', description: 'Clear selections. Choose seasons and episodes yourself; new seasons stay unselected.' },
  { value: 'binge', label: 'Binge plan', description: 'Want exactly the episodes the show\'s binge plan admits, and nothing else. Checkboxes play no part; after the plan ends the show wants nothing until you pick another mode.' },
]

// ADDABLE_MONITOR_MODES are the modes a new series can start in. A show
// starts in binge mode only when a binge plan adds it.
export const ADDABLE_MONITOR_MODES = SERIES_MONITOR_MODES.filter((option) => option.value !== 'binge')

export function monitorLabel(mode?: SeriesMonitorMode): string {
  return SERIES_MONITOR_MODES.find((option) => option.value === (mode ?? 'all'))?.label ?? 'All episodes'
}
