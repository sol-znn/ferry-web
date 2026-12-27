/** Satoshis with thousands separators. The unit is always shown: an amount
 *  without one is how a swap gets funded off by a factor of 100,000,000. */
export function sats(n: number | undefined): string {
  return typeof n === 'number' ? `${n.toLocaleString('en-US')} sat` : '—'
}

export function height(n: number | undefined): string {
  return typeof n === 'number' ? n.toLocaleString('en-US') : '—'
}

/** "2026-09-03T14:22:07Z" → "2026-09-03 14:22:07", which is what the event log
 *  and the locktime both want: sortable, unambiguous, no locale surprises. */
export function stamp(iso: string | undefined): string {
  if (!iso) return '—'
  return iso.replace('T', ' ').replace(/\..*/, '').replace('Z', '')
}

/**
 * A Unix time in seconds as "YYYY-MM-DD HH:MM:SS" UTC, or a dash when it is
 * not a time a Date can hold. Total: it never throws. A timestamp on the
 * board is chosen by whoever signed the event, a relay delivers whatever a
 * key will sign, and `toISOString()` throws on a value outside the range a
 * Date supports -- inside a shared render, that takes every neighbouring row
 * down with the one bad one. Go refuses such stamps at the read boundary;
 * this is what makes that not the only thing standing between a stamp and a
 * blank inbox.
 */
export function whenUTC(seconds: number | undefined): string {
  return (
    isoUTC(seconds)
      .replace('T', ' ')
      .replace(/\.\d{3}Z$/, '') || '—'
  )
}

/** The same as an ISO string, or '' when it cannot be one. */
export function isoUTC(seconds: number | undefined): string {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds)) return ''
  const ms = seconds * 1000
  // The range a Date is defined over: ±8.64e15 ms around the epoch.
  if (Math.abs(ms) > 8.64e15) return ''
  try {
    return new Date(ms).toISOString()
  } catch {
    return ''
  }
}

/** Whether a locktime that has already passed. Purely for display. */
export function isPast(iso: string | undefined): boolean {
  if (!iso) return false
  const t = Date.parse(iso)
  return Number.isFinite(t) && t < Date.now()
}

/** The same amount in BTC. Sats are the unit the protocol works in and the one
 *  a swap is agreed in; BTC is the one most people can picture, so both are
 *  shown wherever an amount is entered or funded. */
export function btc(n: number | undefined): string {
  if (typeof n !== 'number' || !Number.isFinite(n)) return '—'
  const s = (n / 1e8).toFixed(8).replace(/0+$/, '').replace(/\.$/, '')
  return `${s} BTC`
}

/** "in 47 h" / "6 min ago" — a locktime in the terms people reason about.
 *  Always shown beside the exact stamp, never instead of it: "in 2 days" is
 *  what you understand, and the timestamp is what you plan around. */
export function until(iso: string | undefined): string {
  if (!iso) return ''
  const t = Date.parse(iso)
  if (!Number.isFinite(t)) return ''
  const mins = Math.round((t - Date.now()) / 60000)
  const m = Math.abs(mins)
  const span =
    m < 60 ? `${m} min` : m < 2880 ? `${Math.round(m / 60)} h` : `${Math.round(m / 1440)} days`
  return mins < 0 ? `${span} ago` : `in ${span}`
}

/** The ZTS the Go side fills in when a swap does not name a token.
 *  Mirrors znn.ZnnTokenStandard in wasm/znn. Exported because "blank" and this
 *  are one term, and anything comparing two tokens has to know that. */
export const ZNN_ZTS = 'zts1znnxxxxxxxxxxxxx9z4ulx'

/** Whether a token standard denotes ZNN (blank defaults to ZNN everywhere). */
export function isZnnToken(std: string | undefined): boolean {
  const s = (std ?? '').trim().toLowerCase()
  return !s || s === ZNN_ZTS
}

/** A token standard as a compact inline label. ZNN is spelled out; anything
 *  else keeps a shortened zts prefix/suffix so nobody is told a friendly name
 *  for an unverified token. Use `tokenFullName` wherever a non-ZNN token is a
 *  term of a trade so a lookalike prefix cannot spoof another token. */
export function tokenName(std: string | undefined): string {
  if (isZnnToken(std)) return 'ZNN'
  const s = (std ?? '').trim()
  return s.length > 15 ? `${s.slice(0, 9)}…${s.slice(-4)}` : s
}

/** The full, un-shortened token label: 'ZNN' for ZNN, or the full ZTS string
 *  verbatim for any custom token. */
export function tokenFullName(std: string | undefined): string {
  if (isZnnToken(std)) return 'ZNN'
  return (std ?? '').trim()
}

/** Normalise a Zenon decimal amount for display, stripping whitespace (including
 *  non-breaking spaces that could push a token label out of view) and redundant
 *  leading/trailing zeroes without changing its numeric value. */
export function formatZenonAmt(raw: string | undefined): string {
  const s = (raw ?? '').replace(
    /[\s\u00a0\u2000-\u200f\u2028-\u202f\u205f-\u206f\u3000\ufeff]/g,
    '',
  )
  if (!s) return '—'
  if (/^\d+(?:\.\d+)?$/.test(s)) {
    const [whole = '0', frac = ''] = s.split('.')
    const normWhole = whole.replace(/^0+/, '') || '0'
    const normFrac = frac.replace(/0+$/, '')
    return normFrac ? `${normWhole}.${normFrac}` : normWhole
  }
  const n = Number(s)
  return Number.isFinite(n) && n > 0 ? String(n) : s
}
