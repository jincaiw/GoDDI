/**
 * Format an API timestamp for display.
 * Go zero time serialises as 0001-01-01T00:00:00Z, which JavaScript
 * formats as 1/1/1 08:05:43 in Asia/Shanghai. Treat it as unknown.
 */
export function formatAPITime(value: string | null | undefined, empty = "-"): string {
  if (!value) return empty
  const text = String(value).trim()
  if (!text) return empty
  if (text.startsWith("0001-01-01") || text === "0000-00-00 00:00:00") return empty
  const date = new Date(text)
  if (Number.isNaN(date.getTime())) return empty
  // T138: an operator must be able to tell which zone a displayed time is in.
  // A bare local string hides that; append the runtime's explicit offset while
  // leaving the API/DB fact untouched in UTC. timeZoneName: shortOffset yields
  // e.g. "GMT+8" (or "UTC" where the runtime has no offset).
  const locale = typeof document === 'undefined' ? undefined : document.documentElement.lang || undefined
  return new Intl.DateTimeFormat(locale, {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
    timeZoneName: 'shortOffset'
  }).format(date)
}

/**
 * R12-012: the browser's tzdb is not the authority. Return the server's UTC
 * fact next to the locally rendered value so an operator can always read the
 * authoritative instant, whatever tzdb version the browser ships.
 */
export function formatAPITimeWithUTC(value: string | null | undefined, empty = "-"): string {
  if (!value) return empty
  const text = String(value).trim()
  if (!text) return empty
  const date = new Date(text)
  if (Number.isNaN(date.getTime())) return empty
  // Rendered through Intl in UTC so the page shows a readable instant with an
  // explicit "UTC" offset, never a raw ISO string (route-audit forbids those).
  const locale = typeof document === 'undefined' ? undefined : document.documentElement.lang || undefined
  const utc = new Intl.DateTimeFormat(locale, {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
    timeZone: 'UTC',
    timeZoneName: 'shortOffset'
  }).format(date)
  return `${formatAPITime(value)} · ${utc}`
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
