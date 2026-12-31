// Reuse the two formatters across table rows. Refresh on language or system
// offset changes, never cache the date itself or infer its historical offset.
const dateFields: Intl.DateTimeFormatOptions = {
  year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit',
  hour12: false, timeZoneName: 'shortOffset'
}
let localFormat: Intl.DateTimeFormat | undefined
let utcFormat: Intl.DateTimeFormat | undefined
let language: string | undefined
let offset: number | undefined

function formatDate(date: Date, utc = false) {
  const locale = typeof document === 'undefined' ? undefined : document.documentElement.lang || undefined
  const current = new Date().getTimezoneOffset()
  if (language !== locale || offset !== current) {
    language = locale
    offset = current
    localFormat = undefined
    utcFormat = undefined
  }
  if (utc) {
    utcFormat ??= new Intl.DateTimeFormat(locale, { ...dateFields, timeZone: 'UTC' })
    return utcFormat.format(date)
  }
  localFormat ??= new Intl.DateTimeFormat(locale, dateFields)
  return localFormat.format(date)
}

/** Go zero timestamps are missing data, including in paired UTC views. */
function apiDate(value: string | null | undefined) {
  if (!value) return null
  const text = String(value).trim()
  if (!text || text.startsWith('0001-01-01') || text === '0000-00-00 00:00:00') return null
  const date = new Date(text)
  return Number.isNaN(date.getTime()) ? null : date
}

export function formatAPITime(value: string | null | undefined, empty = '-'): string {
  const date = apiDate(value)
  return date ? formatDate(date) : empty
}

// Audit rows always show both clocks. Compact operational views may collapse
// identical strings, while retaining an explicit zone even at zero offset.
export function formatAPITimeWithUTC(value: string | null | undefined, empty = '-', compact = false): string {
  const date = apiDate(value)
  if (!date) return empty
  const local = formatDate(date)
  const utc = formatDate(date, true)
  return compact && local === utc ? utc : `${local} · ${utc}`
}

// Native datetime-local inputs do not accept a UTC suffix. Use the offset for
// the selected instant (it may differ from today's across a DST boundary).
export function toLocalInput(date: Date): string {
  return new Date(date.getTime() - date.getTimezoneOffset() * 60_000).toISOString().slice(0, 19)
}

export function logTime(date: Date): string {
  return date.toISOString().slice(0, 19).replace('T', ' ')
}

export function recentLogWindow(end = new Date()) {
  return { start_time: logTime(new Date(end.getTime() - 900_000)), end_time: logTime(end) }
}
