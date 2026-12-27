import {ZNN_ZTS, btc, formatZenonAmt, isZnnToken, tokenFullName} from './format.ts'
import type {ChainFingerprint, Leg, Role} from '@/types'

/** Minimal board trade terms kept in session state so navigating away and back
 *  never discards what the two sides agreed on the board. */
export interface BoardTradeTerms {
  leg: Leg
  role: Role
  amountSats: number
  zenonAmount: string
  zenonToken: string
}

/** Live create-form values compared against the retained board trade. */
export interface SwapFormTerms {
  leg: Leg
  role: Role
  amountSats: string | number
  zenonAmount: string
  zenonToken: string
}

export interface BoardTermDiff {
  label: string
  agreed: string
  actual: string
}

/**
 * Compare the live create form against the trade agreed on the board.
 *
 * Comparing the form itself (rather than only `decoded`) means a failed
 * subsequent decode, a manual edit, or any overwritten term can never slip past
 * the guard: whenever the form disagrees with the agreed board trade on leg,
 * role, Bitcoin sats, Zenon token, or Zenon amount, every difference is listed
 * and requires explicit confirmation before Create is enabled.
 */
export function computeBoardDrift(
  agreed: BoardTradeTerms | null,
  form: SwapFormTerms,
): BoardTermDiff[] {
  if (!agreed) return []
  const diffs: BoardTermDiff[] = []
  const add = (label: string, want: string, got: string) =>
    diffs.push({label, agreed: want || '(blank)', actual: got || '(blank)'})

  const normToken = (s?: string) => (isZnnToken(s) ? ZNN_ZTS : (s ?? '').trim().toLowerCase())
  const normAmt = (s?: string) => formatZenonAmt(s)
  const formSats = Number(form.amountSats || 0)

  if (form.leg !== agreed.leg) add('your Bitcoin leg', agreed.leg, form.leg)
  if (form.role !== agreed.role) add('your role', agreed.role, form.role)
  if (formSats !== agreed.amountSats) {
    add(
      'Bitcoin amount',
      `${agreed.amountSats} sat (${btc(agreed.amountSats)})`,
      `${formSats} sat (${btc(formSats)})`,
    )
  }
  if (normToken(form.zenonToken) !== normToken(agreed.zenonToken)) {
    add('Zenon token', tokenFullName(agreed.zenonToken), tokenFullName(form.zenonToken))
  }
  if (normAmt(form.zenonAmount) !== normAmt(agreed.zenonAmount)) {
    add('Zenon amount', normAmt(agreed.zenonAmount), normAmt(form.zenonAmount))
  }

  return diffs
}

export interface AutoAttachInput {
  sessionActive: boolean
  sessionSwapId: string
  currentRoomId: string
  hasDecodedOffer: boolean
  decodedFrom: string
  sessionOfferRaw: string
  sessionOfferRoomId: string
  hasAgreedBoardTrade: boolean
  agreedBoardRoomId: string
  hasBoardDrift: boolean
}

/**
 * Decide whether creating this swap should automatically attach to the open
 * session without requiring the opt-in checkbox.
 *
 * Rules:
 *  - Never auto-attach if no session is open, or if the session is already
 *    attached to another swap.
 *  - If an offer has been decoded into the form, auto-attach ONLY when that
 *    exact decoded offer arrived on THIS session room. A third party's pasted
 *    offer must never auto-attach to a board peer's open session even when a
 *    board trade is still standing.
 *  - If no offer is decoded, auto-attach ONLY when the form originates from
 *    THIS session's board trade and still matches it.
 */
export function shouldAutoAttachSession(in_: AutoAttachInput): boolean {
  if (!in_.sessionActive || Boolean(in_.sessionSwapId) || !in_.currentRoomId) return false
  if (in_.hasDecodedOffer) {
    return (
      Boolean(in_.sessionOfferRaw) &&
      in_.sessionOfferRoomId === in_.currentRoomId &&
      in_.decodedFrom === in_.sessionOfferRaw
    )
  }
  return (
    in_.hasAgreedBoardTrade && in_.agreedBoardRoomId === in_.currentRoomId && !in_.hasBoardDrift
  )
}

/**
 * Strip local node error details (which embed custom Esplora/Zenon URLs,
 * hostnames, and ports) before publishing a chain fingerprint to a peer over a
 * session.
 */
export function sanitizeChainForPeer(raw: ChainFingerprint): ChainFingerprint {
  return {
    ...raw,
    ...(raw.btcError ? {btcError: 'unavailable'} : {}),
    ...(raw.znnError ? {znnError: 'unavailable'} : {}),
  }
}
