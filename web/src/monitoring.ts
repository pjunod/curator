export type SeriesMonitorMode = 'all' | 'latest' | 'future' | 'new_seasons' | 'first_season' | 'none' | 'binge'

export const SERIES_MONITOR_MODES: { value: SeriesMonitorMode; label: string; description: string }[] = [
  { value: 'all', label: 'All episodes', description: 'Select all regular seasons and episodes, including future additions.' },
  { value: 'latest', label: 'Latest and future seasons', description: 'Select the latest season and seasons that follow it.' },
  { value: 'future', label: 'Future episodes', description: 'Select episodes airing today or later, including new seasons. Earlier episodes stay unselected.' },
  { value: 'new_seasons', label: 'New seasons', description: 'Select seasons that have not started airing yet and seasons announced later.' },
  { value: 'first_season', label: 'First season only', description: 'Select the first season. Later seasons arrive in the library unmonitored; tick them and search when you get there.' },
  { value: 'none', label: 'Manual selection', description: 'Clear selections. Choose seasons and episodes yourself; new seasons stay unselected.' },
  { value: 'binge', label: 'Binge', description: 'Anyone in Cinema can join the show\'s binge; Curator keeps the next few episodes ready for the people watching and offloads what all of them have seen, within a budget. The show wants nothing else, and nothing at all until someone joins. Pick another mode to turn binge off.' },
]

// ADDABLE_MONITOR_MODES are the modes a show can be switched to directly.
// Binge is turned on with its own dialog (its budget and settings), from
// Add media or the show's binge panel, so it is not among them.
export const ADDABLE_MONITOR_MODES = SERIES_MONITOR_MODES.filter((option) => option.value !== 'binge')

export function monitorLabel(mode?: SeriesMonitorMode): string {
  return SERIES_MONITOR_MODES.find((option) => option.value === (mode ?? 'all'))?.label ?? 'All episodes'
}
