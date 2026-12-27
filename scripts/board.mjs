// Checks board ZTS token handling and amount normalisation:
//   - rate() and satsPerZnn() return NaN for non-ZNN tokens so a worthless
//     custom token can never rank or read as a ZNN/BTC offer.
//   - applyFilters excludes non-ZNN posts from 'buy-znn' / 'sell-znn' filters.
//   - sortListings puts non-ZNN / NaN rates strictly after ZNN offers.
//   - tokenName / tokenFullName / isZnnToken / formatZenonAmt handle custom ZTS
//     standards, case differences, and Unicode whitespace cleanly.
//
//   node --experimental-strip-types scripts/board.mjs
import {dirname, resolve} from 'node:path'
import {fileURLToPath, pathToFileURL} from 'node:url'

const here = dirname(fileURLToPath(import.meta.url))
const fmt = await import(pathToFileURL(resolve(here, '../ui/src/core/format.ts')).href)
const board = await import(pathToFileURL(resolve(here, '../ui/src/core/board.ts')).href)
const guards = await import(pathToFileURL(resolve(here, '../ui/src/core/session-guards.ts')).href)

let fails = 0
const ok = (label, cond, detail = '') => {
  if (cond) console.log(`  ok   ${label}`)
  else {
    fails++
    console.log(`  FAIL ${label}${detail ? `\n       ${detail}` : ''}`)
  }
}

const QSR_ZTS = 'zts1qsrxxxxxxxxxxxxxmrhjll'
const FAKE_ZTS = 'zts1fake0000000000000abcde'

function listing(overrides = {}) {
  const post = {
    v: 1,
    id: overrides.id ?? 'p1',
    network: 'mainnet',
    side: 'receive', // author receives BTC, pays Zenon -> viewer buys Zenon
    role: 'initiator',
    amountSats: 100_000_000, // 1 BTC
    zenonAmt: '1000',
    zenonToken: '',
    status: 'open',
    createdAt: 1_700_000_000,
    expiresAt: 1_700_086_400,
    ...overrides.post,
  }
  return {
    eventId: overrides.eventId ?? `ev-${post.id}`,
    author: overrides.author ?? 'a'.repeat(64),
    publishedAt: post.createdAt,
    post,
    expired: false,
    mine: false,
  }
}

console.log('\ntoken helpers and amount normalisation')
ok('blank token is ZNN', fmt.isZnnToken('') && fmt.isZnnToken(undefined))
ok('ZNN ZTS (upper or lower) is ZNN', fmt.isZnnToken(fmt.ZNN_ZTS) && fmt.isZnnToken(fmt.ZNN_ZTS.toUpperCase()))
ok('custom ZTS is not ZNN', !fmt.isZnnToken(QSR_ZTS) && !fmt.isZnnToken(FAKE_ZTS))
ok('tokenFullName preserves full custom ZTS verbatim', fmt.tokenFullName(FAKE_ZTS) === FAKE_ZTS, fmt.tokenFullName(FAKE_ZTS))
ok('tokenFullName returns ZNN for blank and ZNN_ZTS', fmt.tokenFullName('') === 'ZNN' && fmt.tokenFullName(fmt.ZNN_ZTS) === 'ZNN')
ok('tokenName shortens custom ZTS', fmt.tokenName(FAKE_ZTS) === 'zts1fake0…bcde', fmt.tokenName(FAKE_ZTS))
ok('formatZenonAmt strips NBSP and zero-width chars', fmt.formatZenonAmt('10\u00a0\u00a0\u200b') === '10', fmt.formatZenonAmt('10\u00a0\u00a0\u200b'))
ok('formatZenonAmt trims leading and trailing zeroes', fmt.formatZenonAmt('0010.500') === '10.5', fmt.formatZenonAmt('0010.500'))
ok('formatZenonAmt handles integer with trailing decimal zeroes', fmt.formatZenonAmt('10.00') === '10', fmt.formatZenonAmt('10.00'))

console.log('\nboard rate, filter, and sort for non-ZNN offers')
const znnCheap = listing({id: 'znn-cheap', post: {zenonAmt: '500', createdAt: 100}})
const znnBetter = listing({id: 'znn-better', post: {zenonAmt: '1200', zenonToken: fmt.ZNN_ZTS, createdAt: 101}})
const fakeHuge = listing({id: 'fake-huge', post: {zenonAmt: '999999999', zenonToken: FAKE_ZTS, createdAt: 102}})

ok('rate() computes ZNN/BTC for ZNN posts', board.rate(znnBetter.post) === 1200, String(board.rate(znnBetter.post)))
ok('rate() returns NaN for non-ZNN token', Number.isNaN(board.rate(fakeHuge.post)), String(board.rate(fakeHuge.post)))
ok('satsPerZnn() returns NaN for non-ZNN token', Number.isNaN(board.satsPerZnn(fakeHuge.post)), String(board.satsPerZnn(fakeHuge.post)))
ok('tokenRate() still computes own-token rate for display', board.tokenRate(fakeHuge.post) === 999999999)
ok('satsPerToken() still computes sat/token for display', board.satsPerToken(fakeHuge.post) > 0)

const buyFiltered = board.applyFilters([znnCheap, znnBetter, fakeHuge], {
  ...board.DEFAULT_FILTERS,
  direction: 'buy-znn',
})
ok(
  'buy-znn filter excludes non-ZNN posts',
  buyFiltered.length === 2 && !buyFiltered.some((l) => l.post.id === 'fake-huge'),
  buyFiltered.map((l) => l.post.id).join(','),
)

const anyFiltered = board.applyFilters([znnCheap, znnBetter, fakeHuge], {
  ...board.DEFAULT_FILTERS,
  direction: 'any',
})
ok('any direction filter still shows custom ZTS posts', anyFiltered.length === 3)

const buySorted = board.sortListings([fakeHuge, znnCheap, znnBetter], {
  ...board.DEFAULT_FILTERS,
  direction: 'buy-znn',
  sort: 'rate',
})
ok(
  'best-rate sort puts ZNN best first and non-ZNN strictly last',
  buySorted.map((l) => l.post.id).join(',') === 'znn-better,znn-cheap,fake-huge',
  buySorted.map((l) => l.post.id).join(','),
)

const sellZnnLow = listing({id: 'sell-low', post: {side: 'send', zenonAmt: '500', createdAt: 100}})
const sellZnnHigh = listing({id: 'sell-high', post: {side: 'send', zenonAmt: '1500', createdAt: 101}})
const sellFake = listing({id: 'sell-fake', post: {side: 'send', zenonAmt: '1', zenonToken: FAKE_ZTS, createdAt: 102}})
const sellSorted = board.sortListings([sellFake, sellZnnHigh, sellZnnLow], {
  ...board.DEFAULT_FILTERS,
  direction: 'sell-znn',
  sort: 'rate',
})
ok(
  'sell-znn best-rate sort puts lowest ZNN first and non-ZNN strictly last',
  sellSorted.map((l) => l.post.id).join(',') === 'sell-low,sell-high,sell-fake',
  sellSorted.map((l) => l.post.id).join(','),
)

console.log('\nboard drift, session auto-attach, and chain fingerprint redaction')
const agreed = {
  leg: 'send',
  role: 'participant',
  amountSats: 100_000,
  zenonAmount: '1200',
  zenonToken: '',
}
ok(
  'identical form (including 1200.00 and explicit ZNN_ZTS) has no board drift',
  guards.computeBoardDrift(agreed, {
    leg: 'send',
    role: 'participant',
    amountSats: '100000',
    zenonAmount: '1200.00',
    zenonToken: fmt.ZNN_ZTS,
  }).length === 0,
)
const amtDrift = guards.computeBoardDrift(agreed, {
  leg: 'send',
  role: 'participant',
  amountSats: '100000',
  zenonAmount: '1',
  zenonToken: '',
})
ok(
  'altered Zenon amount on the form flags board drift even without a decoded offer',
  amtDrift.length === 1 && amtDrift[0].label === 'Zenon amount' && amtDrift[0].actual === '1',
  JSON.stringify(amtDrift),
)
const multiDrift = guards.computeBoardDrift(agreed, {
  leg: 'receive',
  role: 'initiator',
  amountSats: '50000',
  zenonAmount: '1200',
  zenonToken: FAKE_ZTS,
})
ok(
  'altered leg, role, sats, and token are all flagged',
  multiDrift.length === 4,
  JSON.stringify(multiDrift),
)

const baseAttach = {
  sessionActive: true,
  sessionSwapId: '',
  currentRoomId: 'room-bob',
  hasDecodedOffer: false,
  decodedFrom: '',
  sessionOfferRaw: '',
  sessionOfferRoomId: '',
  hasAgreedBoardTrade: true,
  agreedBoardRoomId: 'room-bob',
  hasBoardDrift: false,
}
ok('board trade on matching unattached room auto-attaches', guards.shouldAutoAttachSession(baseAttach))
ok(
  'third-party pasted offer does NOT auto-attach to board peer session',
  !guards.shouldAutoAttachSession({
    ...baseAttach,
    hasDecodedOffer: true,
    decodedFrom: 'swapoffer1:carol',
    sessionOfferRaw: '',
    sessionOfferRoomId: '',
  }),
)
ok(
  'offer delivered by same session room auto-attaches',
  guards.shouldAutoAttachSession({
    ...baseAttach,
    hasDecodedOffer: true,
    decodedFrom: 'swapoffer1:bob',
    sessionOfferRaw: 'swapoffer1:bob',
    sessionOfferRoomId: 'room-bob',
  }),
)
ok(
  'offer from a previous session room does NOT auto-attach to a new room',
  !guards.shouldAutoAttachSession({
    ...baseAttach,
    currentRoomId: 'room-new',
    hasDecodedOffer: true,
    decodedFrom: 'swapoffer1:bob',
    sessionOfferRaw: 'swapoffer1:bob',
    sessionOfferRoomId: 'room-bob',
  }),
)
ok(
  'board trade from a previous room does NOT auto-attach to a new room',
  !guards.shouldAutoAttachSession({...baseAttach, currentRoomId: 'room-new'}),
)
ok(
  'already-attached session never auto-attaches a second swap',
  !guards.shouldAutoAttachSession({...baseAttach, sessionSwapId: 'existing-swap'}),
)
ok(
  'board trade with unconfirmed drift does NOT auto-attach',
  !guards.shouldAutoAttachSession({...baseAttach, hasBoardDrift: true}),
)

const sanitized = guards.sanitizeChainForPeer({
  btcNetwork: 'mainnet',
  btcError: 'GET http://192.168.1.50:3000/blocks/tip/height: connection refused',
  znnError: 'dial ws://secret-node.lan:35998: timeout',
})
ok(
  'sanitizeChainForPeer strips private node URLs from both error fields',
  sanitized.btcError === 'unavailable' && sanitized.znnError === 'unavailable',
  JSON.stringify(sanitized),
)
const cleanChain = guards.sanitizeChainForPeer({btcNetwork: 'mainnet', znnChainId: 1})
ok(
  'sanitizeChainForPeer leaves clean fingerprints untouched',
  cleanChain.btcError === undefined && cleanChain.znnError === undefined && cleanChain.znnChainId === 1,
)

console.log(fails === 0 ? '\nall checks passed' : `\n${fails} FAILED`)
process.exit(fails === 0 ? 0 : 1)
