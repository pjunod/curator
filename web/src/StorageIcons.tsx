// Inline outline icons for the storage views, drawn after Tabler Icons
// (MIT, https://tabler.io/icons) so they match the approved mockups without
// an icon font.
import type { ReactNode } from 'react'

export type StorageIconName = 'database' | 'server' | 'download' | 'archive' | 'eye-off' | 'arrows-right-left' | 'trash' | 'chevron-right' | 'device-tv'

const PATHS: Record<StorageIconName, ReactNode> = {
  database: <><ellipse cx="12" cy="6" rx="8" ry="3" /><path d="M4 6v6a8 3 0 0 0 16 0V6" /><path d="M4 12v6a8 3 0 0 0 16 0v-6" /></>,
  server: <><rect x="3" y="4" width="18" height="8" rx="3" /><rect x="3" y="12" width="18" height="8" rx="3" /><path d="M7 8v.01M7 16v.01" /></>,
  download: <><path d="M4 17v2a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-2" /><path d="M7 11l5 5 5-5" /><path d="M12 4v12" /></>,
  archive: <><rect x="3" y="4" width="18" height="4" rx="2" /><path d="M5 8v10a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8" /><path d="M10 12h4" /></>,
  'eye-off': <><path d="M10.585 10.587a2 2 0 0 0 2.829 2.828" /><path d="M16.681 16.673A8.717 8.717 0 0 1 12 18c-3.6 0-6.6-2-9-6 1.272-2.12 2.712-3.678 4.32-4.674m2.86-1.146A9.055 9.055 0 0 1 12 6c3.6 0 6.6 2 9 6-.666 1.11-1.379 2.067-2.138 2.87" /><path d="M3 3l18 18" /></>,
  'arrows-right-left': <><path d="M21 7H3" /><path d="M18 10l3-3-3-3" /><path d="M6 20l-3-3 3-3" /><path d="M3 17h18" /></>,
  trash: <><path d="M4 7h16" /><path d="M10 11v6M14 11v6" /><path d="M5 7l1 12a2 2 0 0 0 2 2h8a2 2 0 0 0 2-2l1-12" /><path d="M9 7V4a1 1 0 0 1 1-1h4a1 1 0 0 1 1 1v3" /></>,
  'chevron-right': <path d="M9 6l6 6-6 6" />,
  'device-tv': <><rect x="3" y="7" width="18" height="13" rx="2" /><path d="M16 3l-4 4-4-4" /></>,
}

export function StorageIcon({ name, size = 16 }: { name: StorageIconName; size?: number }) {
  return <svg className="storage-icon" width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor"
    strokeWidth={2} strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" focusable="false">{PATHS[name]}</svg>
}
