import type {Swap} from '@/types'

/** Where the printed commands come from. */
export const ZNN_CLI_URL = 'https://github.com/zenon-network/znn_cli_dart'

/**
 * znn-cli caps `htlc.create` at 1..24 hours. Nothing on chain does, so this only
 * decides which command is worth printing, never whether a swap is possible: the
 * Syrius extension signs any expiry.
 */
export const ZNN_CLI_MAX_HOURS = 24

/** The two ports a go-zenon node serves the same JSON-RPC on. */
const RPC_HTTP_PORT = '35997'
const RPC_WS_PORT = '35998'

/**
 * The znn-cli `-u` value for a node this app is pointed at.
 *
 * This app takes either endpoint; znn-cli takes only the WebSocket, and "wss
 * instead of https, and one port up" is the kind of translation people get wrong
 * once and then debug for an hour. Returns '' when there is nothing sensible to
 * say, rather than a guess — an invented node URL in a command somebody pastes
 * into a terminal is worse than a placeholder they can see is a placeholder.
 */
export function cliNodeURL(appURL: string | undefined): string {
  const raw = (appURL ?? '').trim()
  if (!raw) return ''
  let u: URL
  try {
    u = new URL(raw)
  } catch {
    return ''
  }
  if (u.protocol === 'ws:' || u.protocol === 'wss:') return u.toString().replace(/\/$/, '')

  const secure = u.protocol === 'https:'
  const port = u.port === RPC_HTTP_PORT || u.port === '' ? RPC_WS_PORT : u.port
  return `${secure ? 'wss' : 'ws'}://${u.hostname}:${port}`
}

/**
 * Text that is not a command, as comment lines. Every physical line gets its
 * own `# `, because this block is copied into a terminal and a newline inside
 * a message -- an error body relayed from a node this browser was pointed at,
 * say -- would otherwise end the comment and start a command. Carriage returns
 * count as line breaks for the same reason.
 */
export function comment(text: string): string[] {
  return text.split(/\r\n|\r|\n/).map((l) => `# ${l}`)
}

/**
 * A value as one POSIX shell word: single-quoted, with any single quote inside
 * it written as the quote-escape-quote idiom. Nothing else in a single-quoted
 * word is special to a shell -- not `$`, not a backtick, not a space, not a
 * newline -- so whatever the value holds, the shell hands it to znn-cli as one
 * argument. Every value that reaches a runnable line goes through this. The
 * values are already validated upstream (a Zenon address, a token standard, a
 * plain decimal, hex, a URL); this is what makes that validation not the only
 * thing standing between a stranger's field and a terminal.
 */
export function shellWord(value: string): string {
  return `'${value.replace(/'/g, `'\\''`)}'`
}

/**
 * The placeholders a person fills in themselves -- which keystore, which
 * account, the passphrase -- are printed as placeholders, unquoted, so they
 * look like what they are. Everything with a value is quoted.
 */
function word(value: string | undefined, placeholder: string): string {
  return value ? shellWord(value) : placeholder
}

/** How the printed commands should name the user's own signing account. */
export interface CommandContext {
  /** The Zenon node this browser is set to, translated to znn-cli's transport. */
  nodeURL?: string
}

/**
 * The Zenon leg as znn-cli commands, for anyone driving it from a terminal
 * rather than through the Syrius extension. Creating and unlocking an HTLC are
 * signed operations and ferry never holds Zenon keys, so either way the signing
 * happens somewhere else.
 *
 * Everything the app knows is filled in. What is left as a placeholder is
 * exactly what only the user can supply — which keystore, which account index,
 * the passphrase — and those are marked as placeholders rather than looking like
 * values. A printed command that is nearly right is a command somebody runs
 * without reading.
 */
export function znnCommands(sw: Swap, ctx: CommandContext = {}): string {
  const lines: string[] = []
  const token = sw.zenon?.tokenStandard || 'ZNN'
  const hours = sw.zenon?.expirationHours
  const amount = sw.zenon?.amountDisplay || '<amount>'
  const peer = sw.zenon?.peerAddress || '<counterparty z1 address>'
  const self = sw.zenon?.selfAddress
  const ours = sw.btcLegIsInitiators ? "participant's" : "initiator's"

  // -k names the keystore (its file name, or the address it holds), -i the
  // account index inside it, -p the passphrase and -u the node.
  const node = ` -u ${word(ctx.nodeURL, '<wss://your-node:35998>')}`
  const cliFlags = ` -k ${word(self, '<your keystore>')} -i <account index> -p <passphrase>${node}`

  lines.push(`# znn-cli — ${ZNN_CLI_URL}`)
  lines.push('')

  if (sw.zenonHtlcIsOurs) {
    // This user sends ZNN, so this user creates the Zenon HTLC.
    lines.push('# You send ZNN, so you create the Zenon HTLC. Your keys stay in your wallet.')
    if (!hours) lines.push('# (the expiry is filled in once the Bitcoin locktime is known)')
    lines.push(
      `# htlc.create <recipient> <token> <amount> <hours> <hashtype> <hashlock>` +
        ` — hashType 1 = SHA-256, which is what Bitcoin's OP_SHA256 requires.`,
    )
    lines.push(
      `# This is the ${ours} leg, so it must expire ` +
        `${sw.btcLegIsInitiators ? 'BEFORE' : 'AFTER'} the Bitcoin contract.`,
    )
    if (sw.btcLegIsInitiators) {
      // This leg answers the counterparty's Bitcoin funding, and the create
      // is NOT printed as a command for it, whatever the swap record says. The
      // wallet button is behind Go's gate twice over -- the funding is read
      // off the chain when the block is built and again before it is signed
      // -- but a command copied into a terminal passes through no gate at
      // all, and every attempt to gate the text on a remembered answer has a
      // moment where the answer is stale. So the terms are printed, as
      // comments, and the command is not: somebody who must use znn-cli for
      // this leg composes it after checking the funding themselves, at the
      // moment they run it.
      lines.push(
        ...comment(
          'No create command is printed for this leg. It answers their Bitcoin payment, ' +
            'and locking ZNN against a payment that can still be replaced or reclaimed ' +
            'hands them the ZNN: they already hold the secret. Use the wallet button ' +
            'above, which checks the funding against the chain when the block is built ' +
            'and again before it is signed.',
        ),
      )
      lines.push('#')
      lines.push(
        ...comment(
          'If you must use znn-cli, check on your own node, immediately before running ' +
            `it, that the contract output is unspent, mined, holds ${sw.amountSats} sat, ` +
            'and that the Bitcoin locktime is far enough away to fit this leg before it. ' +
            'Then htlc.create takes, in order:',
        ),
      )
      // Each term through comment(), whole: these values come from the offer,
      // the form and the chain, and a line break inside one would otherwise
      // end the comment and start a command.
      for (const term of [
        `  recipient  ${peer}`,
        `  token      ${token}`,
        `  amount     ${amount}`,
        `  hours      ${hours || '<hours>'}` +
          (hours && hours > ZNN_CLI_MAX_HOURS
            ? ` (over znn-cli's ${ZNN_CLI_MAX_HOURS}h cap: use the wallet)`
            : ''),
        '  hashtype   1  (SHA-256, what Bitcoin OP_SHA256 requires)',
        `  hashlock   ${sw.secretHashHex}`,
      ]) {
        lines.push(...comment(term))
      }
      if (sw.fundingCommitBlocker) {
        lines.push('#')
        lines.push(...comment(`As of the last refresh: ${sw.fundingCommitBlocker}.`))
      }
    } else if (hours && hours > ZNN_CLI_MAX_HOURS) {
      lines.push(
        `# znn-cli cannot express this leg: it caps htlc.create at ${ZNN_CLI_MAX_HOURS}h and this` +
          ` needs ${hours}h. Use the Syrius extension, which has no cap.`,
      )
    } else {
      // Runnable only once every term of the trade is on the swap. With a
      // term still a placeholder the same line is printed as a comment: a
      // command that is nearly right is a command somebody runs without
      // reading, and `<amount>` in a shell is a redirection, not a hint.
      const complete = Boolean(
        sw.zenon?.peerAddress && sw.zenon?.amountDisplay && hours && sw.secretHashHex,
      )
      const create =
        `znn-cli htlc.create ${word(sw.zenon?.peerAddress, '<counterparty z1 address>')}` +
        ` ${shellWord(token)} ${word(sw.zenon?.amountDisplay, '<amount>')}` +
        ` ${hours ? shellWord(String(hours)) : '<hours>'} 1` +
        ` ${word(sw.secretHashHex, '<hashlock>')}${cliFlags}`
      if (complete) {
        lines.push(create)
      } else {
        lines.push('# Not runnable yet: a term of the trade is still missing from this swap.')
        lines.push('# Add it on the card and this line becomes a command:')
        lines.push(...comment(create))
      }
      lines.push('')
      lines.push('# It will print an id. Paste that into "Zenon HTLC id" above and verify it —')
      lines.push('# verifying your own HTLC is how you catch a typo before they act on it.')
    }
    lines.push('')
    if (sw.secretArrivesOnZenon) {
      lines.push('# When they unlock it, the preimage becomes visible on Zenon. Unlocking DELETES')
      lines.push('# the entry, so ferry reads the preimage out of their unlock transaction on')
      lines.push('# Refresh; if that cannot reach your node, paste it in below by hand.')
    } else {
      lines.push('# You already hold the preimage. Redeem their Bitcoin contract with it once you')
      lines.push('# have audited it; that publishes the preimage on Bitcoin, which is how they')
      lines.push('# unlock this HTLC.')
    }
    lines.push('')
    lines.push('# If the swap stalls, reclaim after expiry:')
    if (sw.zenon?.htlcId) {
      lines.push(`znn-cli htlc.reclaim ${shellWord(sw.zenon.htlcId)}${cliFlags}`)
    } else {
      lines.push(...comment(`znn-cli htlc.reclaim <your htlc id>${cliFlags}`))
    }
  } else {
    // The counterparty sends ZNN, so they create the Zenon HTLC, and this user
    // unlocks it -- which publishes the preimage. The wallet button will not
    // build that block until the HTLC has been verified against the agreed
    // terms, and it reads the entry off the node again immediately before the
    // preimage goes in. A command in a terminal passes through none of that,
    // and a gate on the text that depends on a remembered verdict always has a
    // moment where the verdict is stale. So the runnable line is not printed:
    // the id is, as a comment, and the preimage stays on the card, where it is
    // shown for exactly this purpose, rather than in a block somebody pastes.
    const id = sw.zenon?.htlcId || '<their htlc id>'
    lines.push(
      ...comment(
        sw.btcLegIsInitiators
          ? 'The counterparty creates the Zenon HTLC. Unlocking it publishes the preimage, ' +
              'which is what lets them take the Bitcoin -- so it is only safe against an HTLC ' +
              'that has passed verification, and this page will not print an unlock command: use ' +
              'the wallet button above, which verifies the HTLC against the node before it builds ' +
              'the block. If you must use znn-cli, press Verify HTLC above first and act only on ' +
              'a green verdict; then htlc.unlock takes the id below and the preimage shown on the ' +
              'card.'
          : 'The counterparty created the Zenon HTLC and has already published the preimage on ' +
              'Bitcoin, so this page will not print an unlock command: use the wallet button ' +
              'above, which checks the live HTLC id, token, amount, payee and expiry right before ' +
              'signing. If you must use znn-cli, confirm the HTLC id, token and amount match the ' +
              'swap (a live HTLC paying your address can still be unlocked until expiry even with ' +
              'under 2 hours left); then htlc.unlock takes the id below and the preimage shown on ' +
              'the card.',
      ),
    )
    lines.push(...comment(`  htlc id    ${id}`))
    lines.push('#   preimage   <the preimage shown on the card, once you hold it>')
    lines.push('')
    // The step people miss. Unlocking moves the funds to your address as an
    // unreceived block; on Zenon that is not the same as having them.
    lines.push('# Unlocking sends the ZNN to you as an unreceived block. Collect it after two')
    lines.push('# momentums, or it sits there looking like the unlock did not work:')
    lines.push(`znn-cli receiveAll${cliFlags}`)
    lines.push('')
    if (sw.btcLegIsInitiators) {
      lines.push('# You hold the preimage. Unlocking reveals it on Zenon, which is how they claim')
      lines.push('# the Bitcoin you locked. Do it well before their HTLC expires.')
    } else {
      lines.push('# You do NOT hold the preimage yet. It appears on Bitcoin when they redeem your')
      lines.push('# contract; ferry extracts it automatically on Refresh, then unlock with it.')
    }
  }
  return lines.join('\n')
}
