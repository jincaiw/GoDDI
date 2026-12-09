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
