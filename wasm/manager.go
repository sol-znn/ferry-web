package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/zenon/ferry-web/wasm/chain"
	"github.com/zenon/ferry-web/wasm/znn"
)

// Manager holds the pieces a swap needs and implements the operations the API
// exposes. It owns no keys beyond what is inside each Swap record.
//
// One is assembled per call from the settings that call carried. The browser is
// the only party, so there is no operator whose node choice anybody would need
// to override.
type Manager struct {
	Store   *Store
	Chain   chain.Backend
	Znn     *znn.Client
	Network string
}

// CreateParams are the inputs for starting a new swap.
type CreateParams struct {
	Role       Role   `json:"role"`
	Leg        Leg    `json:"leg"`
	AmountSats int64  `json:"amountSats"`
	DestAddr   string `json:"destAddr"`
	LockHours  int    `json:"lockHours"`

	// SecretHashHex is required when this side is the participant: the
	// initiator chose the secret, so the participant only ever sees its hash.
	SecretHashHex string `json:"secretHashHex"`

	// CounterpartyPKHHex is the other side's Bitcoin pubkey hash. It is
	// required up front only when this side funds the contract.
	CounterpartyPKHHex string `json:"counterpartyPkhHex"`

	ZenonSelfAddress string `json:"zenonSelfAddress"`
	ZenonPeerAddress string `json:"zenonPeerAddress"`
	ZenonToken       string `json:"zenonToken"`
	// ZenonAmount is the decimal amount as typed (10, 1.25), converted to base
	// units with the token's own decimals when an HTLC is verified against it.
	ZenonAmount string `json:"zenonAmount"`

	// Offer is the swapoffer1 string this form was filled in from, when it was
	// filled in from one -- pasted by hand or delivered over a session, which are
	// the same string. Present, it makes the create a JOIN rather than a proposal,
	// and every term it pins is checked against the rest of these params. See
	// Offer.CheckCreate.
	Offer string `json:"offer"`
}

// The lock durations follow the convention the atomic swap literature uses: the
// initiator waits twice as long as the participant, who must be able to refund
// strictly first -- otherwise the initiator could reveal the secret at the last
// moment and claim both legs.
//
// These are per LEG, not per user. Which one a given user's Bitcoin contract
// takes depends on Swap.BitcoinLegIsInitiators; the Zenon leg takes the other.
const (
	initiatorLockHours   = 48
	participantLockHours = 24
)

// defaultLegGap is the gap ferry puts between the two legs when it computes an
// expiry itself. MinLegGap is the floor it will accept from a counterparty;
// this is what it asks for, and it is the difference between the two defaults
// above.
const defaultLegGap = time.Duration(initiatorLockHours-participantLockHours) * time.Hour

// btcLegHours is how long this swap's Bitcoin contract should run for.
func btcLegHours(sw *Swap) int {
	if sw.BitcoinLegIsInitiators() {
		return initiatorLockHours
	}
	return participantLockHours
}

// planZenonLeg records the duration the Zenon HTLC on this swap should be
// created with, derived from the Bitcoin locktime.
//
// Derived rather than fixed because the requirement is a relationship between
// the legs: the initiator's must outlive the participant's. So a counterparty
// who picked an unusual Bitcoin timelock still gets a correctly ordered Zenon
// leg rather than a hardcoded 24 hours.
func planZenonLeg(sw *Swap, now time.Time) {
	if sw.LockTime == 0 {
		return
	}
	if sw.Zenon.HtlcID != "" && sw.Zenon.Verified {
		// A verified HTLC exists; what it should have been is history, and rewriting
		// the advice under the user would only confuse. An HTLC that FAILED
		// verification is not that -- the advice is exactly what is needed to build a
		// replacement, so it keeps being produced.
		return
	}
	btc := time.Unix(sw.LockTime, 0)
	target := btc.Add(-defaultLegGap)
	if sw.ZenonLegIsInitiators() {
		target = btc.Add(defaultLegGap)
	}
	secs := int(target.Sub(now) / time.Second)
	if secs < int(MinLegRemaining/time.Second) {
		// Advising an expiry that verification would reject anyway is worse
		// than admitting there is no room. The Bitcoin leg is too close to
		// expiry to hang a usable Zenon leg off.
		return
	}
	sw.Zenon.ExpirationSeconds = secs
	sw.Zenon.ExpirationHours = wholeHours(secs, int(btc.Sub(now)/time.Second), sw.ZenonLegIsInitiators())
}

// wholeHours renders the planned expiry as the whole-hour figure znn-cli takes.
//
// Round to nearest, because a target 1 second under 24h should read as 24h --
// then clamp into the range that keeps MinLegGap between the legs, because
// rounding must never push the leg past the ordering constraint. Zero means no
// whole hour satisfies it and the caller should use the seconds form.
func wholeHours(secs, btcSecs int, isInitiatorLeg bool) int {
	hours := (secs + 1800) / 3600
	gap := int(MinLegGap / time.Second)
	if isInitiatorLeg {
		// Must expire after the Bitcoin leg: never round below the floor.
		if earliest := (btcSecs + gap + 3599) / 3600; hours < earliest {
			hours = earliest
		}
		return hours
	}
	// Must expire before the Bitcoin leg: never round above the ceiling.
	if latest := (btcSecs - gap) / 3600; hours > latest {
		hours = latest
	}
	if hours < 1 {
		return 0
	}
	return hours
}

// maxLockHours bounds a caller-supplied timelock. A year is far beyond any
// real swap and keeps the locktime inside the range nLockTime can carry.
const maxLockHours = 24 * 365

func legOwner(isInitiators bool) string {
	if isInitiators {
		return "initiator's"
	}
	return "participant's"
}

// noDestNote is emitted once for a funded swap that has no destination address.
// Swaps created now cannot reach that state -- Create requires one -- but a
// record imported from an older backup can, and it is the shape where the
// pre-signed refund is skipped without saying so.
const noDestNote = "WARNING: this swap records no Bitcoin destination address, so the refund " +
	"cannot be pre-signed and neither Redeem nor Refund can build a transaction. Supply one on " +
	"the card, or use the Recover page with the recovery file and an address of your own."

// loggedOnce reports whether msg is already in the event log, so a note emitted
// from Refresh -- which runs on every poll -- appears once rather than burying
// the log in copies of itself.
func loggedOnce(sw *Swap, msg string) bool {
	for i := range sw.Events {
		if sw.Events[i].Message == msg {
			return true
		}
	}
	return false
}

// Create starts a new swap and persists it.
func (m *Manager) Create(p CreateParams) (*Swap, error) {
	if p.Role != RoleInitiator && p.Role != RoleParticipant {
		return nil, fmt.Errorf("role must be %q or %q", RoleInitiator, RoleParticipant)
	}
	if p.Leg != LegSend && p.Leg != LegReceive {
		return nil, fmt.Errorf("leg must be %q or %q", LegSend, LegReceive)
	}
	if p.AmountSats <= 0 {
		return nil, errors.New("amountSats must be positive")
	}
	params, err := NetworkParams(m.Network)
	if err != nil {
		return nil, err
	}
	// Before anything is generated, and before the destination address is even
	// looked at: a swap that disagrees with the offer it answers is not a swap
	// with a fixable field, it is the wrong swap, and the cheapest moment to
	// say so is the one where nothing exists yet.
	if strings.TrimSpace(p.Offer) != "" {
		offer, err := DecodeOffer(strings.TrimSpace(p.Offer))
		if err != nil {
			return nil, fmt.Errorf("the offer this was filled in from no longer decodes: %w", err)
		}
		if err := offer.CheckCreate(m.Network, p); err != nil {
			return nil, err
		}
	}
	// Required, not optional. Both branches of the contract pay this address and
	// there is no other. Without one the refund cannot be pre-signed when
	// funding appears, and neither Redeem nor Refund can build anything -- which
	// is a swap that can be funded and then not spent, discovered after the
	// money is already in the contract.
	p.DestAddr = strings.TrimSpace(p.DestAddr)
	if p.DestAddr == "" {
		return nil, errors.New("a Bitcoin destination address is required: it is where both " +
			"branches of the contract pay, so a swap without one can be funded but not spent")
	}
	if _, err := addressScript(p.DestAddr, params); err != nil {
		return nil, err
	}

	// The three Zenon fields are all optional here -- the addresses are routinely
	// filled in later and a blank token means ZNN -- but a value that IS given has
	// to be the kind of thing the field asks for. A Bitcoin address, a Zenon
	// address and a Zenon token standard are all bech32, and the last two start
	// with the same letter, which is exactly the shape of accident a paste between
	// similar-looking fields produces.
	zenonSelf := strings.TrimSpace(p.ZenonSelfAddress)
	if zenonSelf != "" {
		if _, err := znn.ParseAddress(zenonSelf); err != nil {
			return nil, fmt.Errorf("your Zenon address: %w", err)
		}
	}
	zenonPeer := strings.TrimSpace(p.ZenonPeerAddress)
	if zenonPeer != "" {
		if _, err := znn.ParseAddress(zenonPeer); err != nil {
			return nil, fmt.Errorf("their Zenon address: %w", err)
		}
	}
	// The creation form's blank token field means ZNN. Resolving it now rather
	// than at verification time means the swap record, the printed command and
	// the check all name the same token, and the user can see which one.
	zenonTokenIn := strings.TrimSpace(p.ZenonToken)
	if zenonTokenIn != "" {
		if _, err := znn.ParseTokenStandard(zenonTokenIn); err != nil {
			return nil, fmt.Errorf("Zenon token: %w", err)
		}
	}
	zenonToken := ZenonLeg{TokenStandard: zenonTokenIn}.AgreedToken()

	id, err := NewID()
	if err != nil {
		return nil, err
	}
	key, err := NewSwapKey()
	if err != nil {
		return nil, err
	}

	zenonAmount := strings.TrimSpace(p.ZenonAmount)
	if err := canonicalZenonAmount(zenonAmount); err != nil {
		return nil, err
	}
	if zenonAmount != "" && zeroAmount(zenonAmount) {
		return nil, errors.New("the Zenon amount is zero, which is not an amount; leave it blank " +
			"to fill in later, or give the amount that was agreed")
	}

	now := time.Now().UTC()
	sw := &Swap{
		ID:         id,
		CreatedAt:  now,
		UpdatedAt:  now,
		Network:    m.Network,
		Role:       p.Role,
		Leg:        p.Leg,
		State:      StateDraft,
		Key:        key,
		AmountSats: p.AmountSats,
		DestAddr:   p.DestAddr,
		Zenon: ZenonLeg{
			SelfAddress:   zenonSelf,
			PeerAddress:   zenonPeer,
			TokenStandard: zenonToken,
			AmountDisplay: zenonAmount,
			HashType:      znn.HashTypeSHA256,
			KeyMaxSize:    SecretSize,
		},
	}

	switch p.Role {
	case RoleInitiator:
		secret, hash, err := NewSecret()
		if err != nil {
			return nil, err
		}
		sw.Secret, sw.SecretHash = secret, hash
		sw.log("generated secret, hash %s", hex.EncodeToString(hash))
	case RoleParticipant:
		if p.SecretHashHex == "" {
			return nil, errors.New("participant needs the initiator's secret hash")
		}
		hash, err := hex.DecodeString(p.SecretHashHex)
		if err != nil || len(hash) != 32 {
			return nil, errors.New("secretHashHex must be 32 bytes of hex")
		}
		sw.SecretHash = hash
		sw.log("using initiator's secret hash %s", p.SecretHashHex)
	}

	// The Bitcoin locktime belongs to whichever leg Bitcoin is, not to this
	// user's role: when the user receives BTC the contract is the
	// counterparty's, so it takes the counterparty's duration. For that case
	// this is only a placeholder -- AuditContract replaces it with the real
	// locktime out of the contract they publish.
	hours := p.LockHours
	if hours <= 0 {
		hours = btcLegHours(sw)
	}
	if hours < 1 || hours > maxLockHours {
		return nil, fmt.Errorf("lockHours must be between 1 and %d", maxLockHours)
	}
	sw.LockTime = now.Add(time.Duration(hours) * time.Hour).Unix()
	if err := validLockTime(sw.LockTime); err != nil {
		return nil, err
	}
	planZenonLeg(sw, now)

	// A Zenon leg longer than 24 hours cannot be created with znn-cli, which caps
	// its expirationTime argument. Nothing on chain forbids it, so this is a note
	// about tooling rather than an unsupported swap -- said at creation time
	// instead of after Bitcoin has been funded.
	if sw.Zenon.ExpirationHours > ZnnCliMaxHours {
		sw.log("NOTE: the Zenon leg of this swap runs for %dh, which is over znn-cli's "+
			"1..%dh cap on htlc.create. Use the Syrius extension for that leg; the cap "+
			"is a CLI restriction, not a protocol one.",
			sw.Zenon.ExpirationHours, ZnnCliMaxHours)
	}

	if p.CounterpartyPKHHex != "" {
		pkh, err := hex.DecodeString(p.CounterpartyPKHHex)
		if err != nil || len(pkh) != 20 {
			return nil, errors.New("counterpartyPkhHex must be 20 bytes of hex")
		}
		sw.CounterpartyPKH = pkh
	}

	// When this side funds the contract and already knows the counterparty's
	// pubkey hash, the contract can be built immediately.
	if sw.Leg == LegSend && len(sw.CounterpartyPKH) == 20 {
		if err := sw.BuildSwapContract(); err != nil {
			return nil, err
		}
	}

	sw.log("swap created: role=%s leg=%s amount=%d sat locktime=%s (bitcoin is the %s leg, "+
		"zenon the %s leg, planned zenon expiry %ds)",
		sw.Role, sw.Leg, sw.AmountSats, time.Unix(sw.LockTime, 0).UTC().Format(time.RFC3339),
		legOwner(sw.BitcoinLegIsInitiators()), legOwner(sw.ZenonLegIsInitiators()),
		sw.Zenon.ExpirationSeconds)
	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// SetCounterpartyPKH supplies the other side's pubkey hash and builds the
// contract. Used by the side that funds the Bitcoin contract.
func (m *Manager) SetCounterpartyPKH(id, pkhHex string) (*Swap, error) {
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	if sw.Leg != LegSend {
		return nil, errors.New("only the side funding the Bitcoin contract sets the counterparty pubkey hash; " +
			"the receiving side should submit the counterparty's contract instead")
	}
	pkh, err := hex.DecodeString(strings.TrimSpace(pkhHex))
	if err != nil || len(pkh) != 20 {
		return nil, errors.New("pubkey hash must be 20 bytes of hex")
	}
	// A resend of the hash already built into the contract is nothing new.
	// A different one after the contract has been staked on would rebuild the
	// contract under a funding that pays the old one, so it is refused.
	if bytes.Equal(pkh, sw.CounterpartyPKH) && len(sw.Contract) > 0 {
		return sw, nil
	}
	if committed, why := sw.ContractCommitted(); committed {
		return nil, fmt.Errorf("the contract cannot change now: %s. It was built for their "+
			"pubkey hash %s and a different one (%s) would build a different contract, at a "+
			"different address, under the same funding. If the counterparty needs a different "+
			"key, that is a new swap", why, hex.EncodeToString(sw.CounterpartyPKH), hex.EncodeToString(pkh))
	}
	sw.CounterpartyPKH = pkh
	if err := sw.BuildSwapContract(); err != nil {
		return nil, err
	}
	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// AuditContract accepts the contract published by the counterparty and checks
// that it actually pays this user under the agreed terms.
//
// The single most important check in the flow for the receiving side: a
// contract committing to the wrong hash, the wrong pubkey hash or too short a
// locktime is one whose funds are not really claimable, and the only moment to
// catch that is before anything is sent on the other leg.
func (m *Manager) AuditContract(id, contractHex string) (*Swap, error) {
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	if sw.Leg != LegReceive {
		return nil, errors.New("only the receiving side audits a counterparty contract")
	}
	contract, err := hex.DecodeString(strings.TrimSpace(contractHex))
	if err != nil {
		return nil, fmt.Errorf("contract must be hex: %w", err)
	}
	if sw.Key == nil {
		return nil, errors.New("this swap record has no key, so nothing could redeem the contract")
	}
	details, err := ParseContract(contract)
	if err != nil {
		return nil, err
	}
	params, err := sw.Params()
	if err != nil {
		return nil, err
	}

	// The contract already on this swap is what its funding, its refund and
	// its Zenon leg were committed against. The same bytes again -- a session
	// resend, a re-sync, a second paste -- change nothing and are answered
	// with the swap as it is. Different bytes after a commitment are refused,
	// however well they audit: accepting them would leave the funding
	// outpoint paying the old script while every spend is built for the new
	// one. Before a commitment a re-audit still replaces, which is how a
	// counterparty rebuilding with a better locktime gets a second chance.
	if len(sw.Contract) > 0 {
		if bytes.Equal(contract, sw.Contract) {
			return sw, nil
		}
		if committed, why := sw.ContractCommitted(); committed {
			return nil, fmt.Errorf("this swap's contract cannot change now: %s. A different "+
				"contract arrived (%s, at %s) and was refused; the one already on the swap "+
				"stays. If the counterparty has rebuilt the contract, treat that as a new swap",
				why, hex.EncodeToString(contract[:8])+"…", func() string {
					if a, aerr := ContractAddress(contract, params); aerr == nil {
						return a.String()
					}
					return "an unknown address"
				}())
		}
	}

	if !bytes.Equal(details.PkhRedeem, sw.Key.PKH) {
		return nil, fmt.Errorf("contract lets %s redeem, not this swap's key %s: "+
			"you would not be able to claim these funds",
			hex.EncodeToString(details.PkhRedeem), sw.Key.PKHHex())
	}
	if len(sw.SecretHash) > 0 && !bytes.Equal(details.SecretHash, sw.SecretHash) {
		return nil, fmt.Errorf("contract commits to secret hash %s, this swap uses %s",
			hex.EncodeToString(details.SecretHash), hex.EncodeToString(sw.SecretHash))
	}
	if len(sw.SecretHash) == 0 {
		sw.SecretHash = details.SecretHash
	}

	// The two legs have to be ordered so the INITIATOR's expires last, and this
	// is the moment the counterparty's Bitcoin locktime becomes a fact rather
	// than an assumption. Checking it here is the last point before the user
	// commits anything on Zenon.
	remaining := time.Until(time.Unix(details.LockTime, 0))
	if err := auditLegOrdering(sw, details.LockTime, remaining); err != nil {
		return nil, err
	}

	addr, err := ContractAddress(contract, params)
	if err != nil {
		return nil, err
	}
	sw.Contract = contract
	sw.ContractAddr = addr.String()
	sw.LockTime = details.LockTime
	sw.CounterpartyPKH = details.PkhRefund
	if sw.State == StateDraft {
		sw.State = StateAwaitingFunding
	}
	planZenonLeg(sw, time.Now().UTC())
	sw.log("audited counterparty contract %s: redeemable by our key, locktime %s (%s away), "+
		"which is the %s leg",
		sw.ContractAddr, time.Unix(details.LockTime, 0).UTC().Format(time.RFC3339),
		remaining.Truncate(time.Minute), legOwner(sw.BitcoinLegIsInitiators()))
	if sw.ZenonHtlcIsOurs() && sw.Zenon.ExpirationSeconds > 0 && sw.Zenon.HtlcID == "" {
		sw.log("create your Zenon HTLC with an expiry of %ds (%dh) so it lands on the correct "+
			"side of this contract's locktime",
			sw.Zenon.ExpirationSeconds, sw.Zenon.ExpirationHours)
	}

	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// auditLegOrdering enforces the invariant the whole swap rests on: the
// initiator's leg expires LAST. Otherwise the initiator could let their own leg
// expire, reclaim it, and still claim the participant's leg with the secret --
// taking both sides. The direction of the check depends on which leg the
// audited contract is, which is a property of this user's role.
func auditLegOrdering(sw *Swap, btcLockTime int64, remaining time.Duration) error {
	if remaining < MinLegRemaining {
		return fmt.Errorf("contract locktime is only %s away, under the %s minimum needed to "+
			"act on it; refuse it and ask the counterparty to rebuild with a longer timelock",
			remaining.Truncate(time.Minute), MinLegRemaining)
	}
	if sw.BitcoinLegIsInitiators() {
		// Their Bitcoin contract is the long leg and our Zenon HTLC goes under
		// it, so it has to be long enough to fit one that is still worth acting
		// on after the gap is taken out.
		if need := MinLegGap + MinLegRemaining; remaining < need {
			return fmt.Errorf("contract locktime is %s away, but this is the initiator's leg: "+
				"a Zenon leg must fit under it, expiring at least %s earlier and still leaving %s "+
				"to act, so at least %s is needed. Ask for a longer timelock",
				remaining.Truncate(time.Minute), MinLegGap, MinLegRemaining, need)
		}
		return nil
	}
	// Their Bitcoin contract is the short leg, so our Zenon HTLC -- created first,
	// being the initiator's -- has to outlive it. An expiry recorded from an HTLC
	// that failed verification is not a fact about this swap: treat it as absent.
	if sw.Zenon.ExpirationTime == 0 || !sw.Zenon.Verified {
		// Nothing to compare against yet. Say so rather than passing silently:
		// a skipped check reads exactly like a passed one.
		sw.log("NOTE: this contract is the participant's leg and must expire before your Zenon "+
			"HTLC, but ferry has not seen that HTLC yet so it could not check. Verify it "+
			"(Verify their HTLC) and re-audit before funding anything. Its expiry must be "+
			"after %s.",
			time.Unix(btcLockTime+int64(MinLegGap/time.Second), 0).UTC().Format(time.RFC3339))
		return nil
	}
	if earliest := btcLockTime + int64(MinLegGap/time.Second); sw.Zenon.ExpirationTime < earliest {
		return fmt.Errorf("this contract expires at %s but your Zenon HTLC expires at %s: "+
			"as the initiator yours must expire LAST, by at least %s. Accepting this would let "+
			"the counterparty reclaim on Zenon and still redeem your Bitcoin. Ask them to "+
			"rebuild with a locktime no later than %s",
			time.Unix(btcLockTime, 0).UTC().Format(time.RFC3339),
			time.Unix(sw.Zenon.ExpirationTime, 0).UTC().Format(time.RFC3339),
			MinLegGap,
			time.Unix(sw.Zenon.ExpirationTime-int64(MinLegGap/time.Second), 0).UTC().Format(time.RFC3339))
	}
	return nil
}

// Refresh polls the chain and advances the swap's state.
//
// It is safe to call repeatedly and is the only thing that moves a swap
// forward automatically: funding detected, refund transaction pre-signed,
// counterparty redeem spotted and the secret extracted from it.
func (m *Manager) Refresh(ctx context.Context, id string) (*Swap, error) {
	backend := m.Chain
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	if len(sw.Contract) == 0 {
		return sw, nil // nothing on chain to look at yet
	}
	params, err := sw.Params()
	if err != nil {
		return nil, err
	}

	// Look for the funding output. Keep looking while no output is adopted,
	// while what we have is short of the agreed amount, OR while the currently
	// adopted funding is still unconfirmed (so a replaced/evicted mempool
	// output does not pin the swap to a dead outpoint, and a confirmed output
	// or our own FundingBroadcast takes precedence over a decoy).
	broadcastTxID := ""
	if sw.FundingBroadcast != nil {
		broadcastTxID = sw.FundingBroadcast.TxID
	}
	var utxos []chain.UTXO
	haveUTXOs := false
	if fundingIsOpen(sw) {
		var uerr error
		utxos, uerr = backend.AddressUTXOs(ctx, sw.ContractAddr)
		if uerr != nil {
			return nil, fmt.Errorf("look up contract address: %w", uerr)
		}
		haveUTXOs = true
		// If we had adopted an UNCONFIRMED output and it is no longer listed in
		// the address's UTXOs, check whether it was spent or mined before
		// concluding it was replaced or evicted from the mempool. Never clear
		// funding on transient lookup errors (429/503/network failures), and
		// never switch away from an adopted output that is already known spent.
		fundingSpent := false
		if sw.Funding != nil && !sw.Funding.Confirmed && !outpointInUTXOs(sw.Funding, utxos) {
			spend, serr := backend.OutspendOf(ctx, sw.Funding.TxID, sw.Funding.Vout)
			st, sterr := backend.TxStatus(ctx, sw.Funding.TxID)
			spentKnown := serr == nil && spend != nil && spend.Spent && spend.TxID != ""
			confirmedKnown := sterr == nil && st.Confirmed
			if spentKnown {
				fundingSpent = true
			} else if confirmedKnown {
				sw.Funding.Confirmed = true
				sw.Funding.BlockHeight = st.BlockHeight
			} else {
				// Evicted only when BOTH lookups affirmatively answered (or
				// returned 404 Not Found) that the output is neither spent nor
				// confirmed. A 429/503/network error leaves sw.Funding intact.
				outGone := (serr == nil && spend != nil && !spend.Spent) || chain.IsNotFound(serr)
				statusGone := (sterr == nil && !st.Confirmed) || chain.IsNotFound(sterr)
				if outGone && statusGone {
					sw.log("previously seen unconfirmed funding %s:%d is no longer in the UTXO set "+
						"(replaced or dropped from mempool); rescanning the contract address",
						sw.Funding.TxID, sw.Funding.Vout)
					sw.Funding = nil
					sw.RefundTx = nil
					if sw.SpendPending || sw.RedeemTx != nil {
						sw.RedeemTx = nil
						sw.SpendTxID = ""
						sw.SpendPending = false
					}
					sw.State = StateAwaitingFunding
				}
			}
		}

		best := pickFunding(utxos, sw.AmountSats, broadcastTxID)
		changed := !fundingSpent && best != nil && (sw.Funding == nil ||
			(!sameOutpoint(sw.Funding, best) && outpointBeats(best, sw.Funding, sw.AmountSats, broadcastTxID)))
		if changed {
			if sw.Funding == nil {
				sw.State = StateFunded
				sw.log("funding seen: %s:%d for %d sat (confirmed=%v)",
					best.TxID, best.Vout, best.Value, best.Status.Confirmed)
			} else {
				sw.log("switching funding from %s:%d (%d sat, confirmed=%v) to %s:%d (%d sat, confirmed=%v) "+
					"and re-signing the refund",
					sw.Funding.TxID, sw.Funding.Vout, sw.Funding.Value, sw.Funding.Confirmed,
					best.TxID, best.Vout, best.Value, best.Status.Confirmed)
				sw.RefundTx = nil // it spent the output we just stopped using
				if sw.SpendPending || sw.RedeemTx != nil {
					sw.RedeemTx = nil
					sw.SpendTxID = ""
					sw.SpendPending = false
					sw.State = StateFunded
				}
			}
			sw.Funding = &FundingOutput{
				TxID:  best.TxID,
				Vout:  best.Vout,
				Value: best.Value,
				// The listing already carries the block, so the first depth is
				// free. Height alone is not depth -- that needs the tip, which
				// trackFundingDepth below fetches.
				Confirmed:   best.Status.Confirmed,
				BlockHeight: best.Status.BlockHeight,
			}
			// What the output pays, from the transaction itself. Best effort
			// here -- a listing is not a transaction, and the fetch can fail --
			// because signing is where it is required, and Redeem and Refund
			// fill it in then if it is still missing.
			if err := bindFunding(ctx, backend, sw, params); err != nil && !errors.Is(err, errFundingMismatch) {
				// A mismatch has said its own piece; this is for a transaction
				// that could not be read at all.
				sw.log("could not read the funding transaction to record what it pays: %v", err)
			}

			// Only on a change: this block runs on every refresh while the
			// contract is short or unconfirmed, and repeating these lines would
			// bury the event log in copies of themselves.
			if len(utxos) > 1 {
				sw.log("NOTE: the contract address holds %d unspent outputs. Only the one above is "+
					"spent by a redeem or refund; anything else must be recovered separately with "+
					"`ferry recover` after editing the funding outpoint.", len(utxos))
			}
			if sw.Funding.Value < sw.AmountSats {
				sw.log("WARNING: contract holds %d sat but %d sat was agreed; do not proceed until "+
					"this is resolved", sw.Funding.Value, sw.AmountSats)
			}
		}
	}

	// How deep the funding is. Answering "has it arrived" without answering "is
	// it settled" is what leaves somebody acting on a payment that is still one
	// double-spend away from never having happened.
	trackFundingDepth(ctx, sw, backend)

	// And what it pays, on every poll until it is known, whichever leg this
	// is. A funding that is not bound is not acted on: the card offers no
	// Zenon action and no redeem against it, and no refund is pre-signed. So
	// a chain that could not be read the moment the funding appeared holds
	// the swap, once in the log, rather than letting it move on unverified.
	if sw.Funding != nil && sw.Funding.PkScriptHex == "" {
		if err := bindFunding(ctx, backend, sw, params); err != nil {
			if !loggedOnce(sw, noBindingNote) {
				sw.log("%s", noBindingNote)
			}
		}
	}

	// Check our adopted funding output's spend state FIRST (before scanning
	// historical address transactions) so a normal swap or a spammy address
	// never delays inspecting the real funding.
	if sw.Funding != nil && (sw.SpendPending || (sw.State != StateRedeemed && sw.State != StateRefunded)) {
		spend, err := backend.OutspendOf(ctx, sw.Funding.TxID, sw.Funding.Vout)
		if err == nil {
			if spend.Spent && spend.TxID != "" {
				if !strings.EqualFold(spend.TxID, sw.SpendTxID) ||
					(sw.State != StateRedeemed && sw.State != StateRefunded) {
					if err := m.absorbSpend(ctx, sw, spend.TxID, backend, spend.Status.Confirmed); err != nil {
						sw.log("could not inspect spending transaction %s: %v", spend.TxID, err)
					}
				} else if sw.SpendPending {
					confirmed := spend.Status.Confirmed
					if !confirmed {
						if st, serr := backend.TxStatus(ctx, sw.SpendTxID); serr == nil {
							confirmed = st.Confirmed
						}
					}
					if confirmed {
						sw.SpendPending = false
						sw.log("spending transaction %s is now confirmed on Bitcoin", sw.SpendTxID)
					}
				}
			} else if sw.SpendPending {
				dropped := sw.SpendTxID
				sw.SpendPending = false
				sw.SpendTxID = ""
				// Keep RedeemTx on record (only cleared when sw.Funding itself
				// changes) so a transient stale "unspent" reading cannot lose
				// the previous fee baseline for a subsequent RBF bump.
				if sw.LockTime > 0 && time.Now().Unix() >= sw.LockTime {
					sw.State = StateExpired
				} else {
					sw.State = StateFunded
				}
				sw.log("previously broadcast spend %s is no longer in the mempool; the contract "+
					"output is unspent again", dropped)
			}
		} else if sw.SpendPending && sw.SpendTxID != "" {
			if st, serr := backend.TxStatus(ctx, sw.SpendTxID); serr == nil && st.Confirmed {
				sw.SpendPending = false
				sw.log("spending transaction %s is now confirmed on Bitcoin", sw.SpendTxID)
			}
		}
	}

	// Scan contract transaction history (and any FundingBroadcast) whenever no
	// funding is known yet, the secret is still unknown, OR our current funding
	// is short/unconfirmed and might be outranked by a spent real funding (for
	// example, an initiator who redeemed our payment and then sent dust to the
	// contract address).
	if sw.Funding == nil ||
		((sw.State != StateRedeemed || sw.SpendPending) &&
			(len(sw.Secret) == 0 || sw.Funding.Value < sw.AmountSats || !sw.Funding.Confirmed)) {
		m.scanContractForSpentFunding(ctx, sw, backend, params, broadcastTxID, utxos, haveUTXOs)
	}

	// A funded contract with nowhere to pay is the one shape where the pre-signed
	// refund silently does not happen. Say it on the card rather than leaving the
	// user with a recovery file that quietly has no transaction in it.
	if sw.Funding != nil && sw.Leg == LegSend && sw.DestAddr == "" && !loggedOnce(sw, noDestNote) {
		sw.log("%s", noDestNote)
	}

	// As soon as funding exists and this side holds the refund key, pre-sign
	// the refund so the user can save it. Recovery must not depend on ferry
	// still being around later. Skip if the output has already been spent.
	if sw.Funding != nil && sw.RefundTx == nil && sw.Leg == LegSend && sw.DestAddr != "" &&
		sw.State != StateRedeemed && sw.State != StateRefunded {
		// Not before the funding is bound to what it pays. A pre-signed refund
		// is the one artefact that must be right with nobody watching, and a
		// signature over a spend of an output that pays another script is a
		// recovery file that does not recover. Tried again on the next poll.
		if err := bindFunding(ctx, backend, sw, params); err != nil {
			// Already said, above, once.
		} else {
			feeRate, err := backend.FeeRate(ctx, 6)
			if err != nil {
				feeRate = 2.0
			}
			refund, err := BuildRefund(sw.Contract, *sw.Funding, sw.Key, sw.DestAddr, feeRate, params)
			if err != nil {
				sw.log("could not pre-sign refund: %v", err)
			} else {
				sw.RefundTx = refund
				sw.log("refund transaction pre-signed (%s, %d sat fee); it becomes broadcastable at %s",
					refund.TxID, refund.Fee, time.Unix(sw.LockTime, 0).UTC().Format(time.RFC3339))
			}
		}
	}

	// Pick the preimage up off Zenon, for the one shape that cannot get it from
	// Bitcoin: when the secret arrives on the Zenon leg, this user created the
	// HTLC and the counterparty unlocks it. Unlocking DELETES the entry, but the
	// transaction that did it is in the ledger forever, which is what turns
	// pasting the 64 characters they revealed from a step into a fallback.
	if m.Znn != nil && sw.SecretArrivesOnZenon() && len(sw.Secret) == 0 {
		if secret, ferr := m.Znn.FindPreimage(ctx, sw.unlockPayee(), sw.SecretHash,
			preimageSearchPages, preimageSearchPageSize); ferr == nil {
			sw.Secret = secret
			// Finding it IS the observation that the leg was unlocked -- nothing
			// else puts a matching preimage in a block sent to the contract -- and
			// it is the only one this side will ever get, so it is written down
			// rather than re-derived from holding a secret that may have been
			// pasted in instead.
			sw.Zenon.UnlockSeen = true
			sw.log("preimage recovered from the counterparty's Zenon unlock and checked against "+
				"this swap's hash: %s", hex.EncodeToString(secret))
		} else if !loggedOnce(sw, noPreimageYetNote) {
			// Once, not on every refresh: before they unlock, this failing is
			// the normal state of the swap, not news.
			sw.log("%s", noPreimageYetNote)
		}
	}

	// Flag an expired timelock. What that means depends on the leg: the funder
	// gains the refund branch, while the redeemer loses their safe window and
	// is now racing the funder.
	if sw.State == StateFunded && time.Now().Unix() >= sw.LockTime {
		sw.State = StateExpired
		if sw.Leg == LegSend {
			sw.log("timelock reached; the refund transaction can now be broadcast (Bitcoin " +
				"compares it against the block median time past, which trails real time by " +
				"about an hour, so the network may refuse it for a little longer)")
		} else {
			sw.log("timelock reached; this contract can now be refunded by the counterparty. " +
				"Redeeming is still possible but is now a race -- do it immediately or treat " +
				"the Bitcoin leg as lost and reclaim your Zenon leg instead")
		}
	}

	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// How far back to look for a counterparty's unlock. An unlock is one of the
// last things the unlocking address does in a swap, so it is near the top of
// their chain; ten pages of fifty survives a busy account without turning a
// refresh into a ledger crawl.
const (
	preimageSearchPages    = 10
	preimageSearchPageSize = 50
)

// noPreimageYetNote is logged once, because before the counterparty unlocks,
// not finding a preimage is the swap working normally rather than a problem.
const noPreimageYetNote = "watching the counterparty's Zenon address for the unlock that reveals " +
	"the preimage; it will be picked up here automatically, and can still be pasted in by hand"

// confirmationsTracked is how deep this app keeps counting.
//
// Six is the figure the rest of Bitcoin settled on for not coming back, and it
// is where the number stops being interesting: nothing here behaves differently
// at seven, so spending a request per refresh on it would buy nothing.
const confirmationsTracked = 6

// trackFundingDepth updates how many blocks are on top of the funding.
//
// Separate from the scan above because the two stop at opposite moments: that
// scan gives up as soon as the contract holds the agreed amount, which is
// exactly when this starts. Quiet about failure on purpose -- a depth that
// could not be read is a stale number on a card, not a swap in trouble, and an
// event line per poll would bury the funding notice under it.
func trackFundingDepth(ctx context.Context, sw *Swap, backend chain.Backend) {
	if sw.Funding == nil || sw.Funding.Confirmations >= confirmationsTracked {
		return
	}
	status, err := backend.TxStatus(ctx, sw.Funding.TxID)
	if err != nil {
		return
	}
	sw.Funding.Confirmed = status.Confirmed
	sw.Funding.BlockHeight = status.BlockHeight
	if !status.Confirmed || status.BlockHeight <= 0 {
		// Still in the mempool. Zeroed rather than left alone, because a
		// funding that was mined and then reorganised out has to stop claiming
		// the depth it used to have.
		sw.Funding.Confirmations = 0
		return
	}
	tip, err := backend.TipHeight(ctx)
	if err != nil || tip < status.BlockHeight {
		return
	}
	// Counting the block itself, which is what everyone else means by one
	// confirmation.
	sw.Funding.Confirmations = min(tip-status.BlockHeight+1, confirmationsTracked)
}

// RecordFundingBroadcast notes that a payment to the contract has been sent.
//
// It records nothing beyond the id and the time: this is not evidence that the
// contract is funded, and treating it as such would let anyone who can call it
// mark a swap funded without paying. Refresh remains the only thing that can
// say a contract holds money.
func (m *Manager) RecordFundingBroadcast(id, txid string) (*Swap, error) {
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	txid = strings.TrimSpace(txid)
	if !chain.ValidTxID(txid) {
		return nil, fmt.Errorf("%q is not a transaction id", txid)
	}
	if sw.Leg != LegSend {
		return nil, errors.New("only the side funding the Bitcoin contract broadcasts a funding")
	}
	if sw.FundingBroadcast != nil && sw.FundingBroadcast.TxID == txid {
		return sw, nil // the same send, reported twice
	}
	sw.FundingBroadcast = &FundingBroadcast{TxID: txid, At: time.Now().UTC()}
	sw.log("funding broadcast as %s; waiting for a node to list it against the contract address", txid)
	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// fundingIsOpen reports whether Refresh should still scan the contract address
// for funding. Keeps looking while no funding has been seen, while the adopted
// output is short of the agreed amount, or while the adopted output is still
// unconfirmed (so a replaced/evicted mempool payment or a confirmed replacement
// is picked up instead of watching a dead outpoint, even after a redeem was
// broadcast over an unconfirmed funding).
func fundingIsOpen(sw *Swap) bool {
	if (sw.State == StateRedeemed || sw.State == StateRefunded) && !sw.SpendPending {
		return false
	}
	if sw.RedeemTx != nil && sw.State == StateRedeemed && sw.Funding != nil && sw.Funding.Confirmed {
		return false
	}
	return sw.Funding == nil || sw.Funding.Value < sw.AmountSats || !sw.Funding.Confirmed
}

func sameOutpoint(f *FundingOutput, u *chain.UTXO) bool {
	return f != nil && u != nil && f.Vout == u.Vout && strings.EqualFold(f.TxID, u.TxID)
}

func outpointInUTXOs(f *FundingOutput, utxos []chain.UTXO) bool {
	for i := range utxos {
		if sameOutpoint(f, &utxos[i]) {
			return true
		}
	}
	return false
}

// outpointBeats reports whether candidate u outranks existing funding cur:
// covering agreed amount > confirmed > matches our FundingBroadcast > larger value.
func outpointBeats(u *chain.UTXO, cur *FundingOutput, want int64, preferredTxID string) bool {
	if covers, curCovers := u.Value >= want, cur.Value >= want; covers != curCovers {
		return covers
	}
	if u.Status.Confirmed != cur.Confirmed {
		return u.Status.Confirmed
	}
	if preferredTxID != "" {
		uPref := strings.EqualFold(u.TxID, preferredTxID)
		curPref := strings.EqualFold(cur.TxID, preferredTxID)
		if uPref != curPref {
			return uPref
		}
	}
	return u.Value > cur.Value
}

// pickFunding chooses which output at the contract address is the funding.
//
// Prefers: (1) an output covering the agreed amount, (2) a confirmed output,
// (3) the transaction this browser itself broadcast (FundingBroadcast), and
// (4) larger value. That prevents both dust payments and slightly-larger
// unconfirmed replaceable decoys from displacing the real funding.
func pickFunding(utxos []chain.UTXO, want int64, preferredTxID string) *chain.UTXO {
	var best *chain.UTXO
	for i := range utxos {
		u := &utxos[i]
		if u.Value <= 0 {
			continue
		}
		if best == nil {
			best = u
			continue
		}
		if covers, bestCovers := u.Value >= want, best.Value >= want; covers != bestCovers {
			if covers {
				best = u
			}
			continue
		}
		if u.Status.Confirmed != best.Status.Confirmed {
			if u.Status.Confirmed {
				best = u
			}
			continue
		}
		if preferredTxID != "" {
			uPref := strings.EqualFold(u.TxID, preferredTxID)
			bPref := strings.EqualFold(best.TxID, preferredTxID)
			if uPref != bPref {
				if uPref {
					best = u
				}
				continue
			}
		}
		if u.Value > best.Value {
			best = u
		}
	}
	return best
}

// maxSpentCandidateLookups bounds per-refresh OutspendOf calls against
// historical outputs so a spam transaction with dozens of dust outputs to the
// contract address cannot flood the Esplora backend.
const maxSpentCandidateLookups = 16

// scanContractForSpentFunding inspects the contract address's transaction
// history (and any recorded FundingBroadcast) for:
//  1. Any input script in AddressTxs that carries a preimage hashing to
//     sw.SecretHash (self-proving by SHA-256), recording both the secret and
//     which contract output it spent.
//  2. Any spent contract-paying output whose spend reveals the preimage,
//     adopting it over sw.Funding ONLY when it outranks sw.Funding (so a spent
//     400k funding beats a 546-sat dust decoy, while a spent 5k side output
//     never displaces a live 400k funding).
//  3. When sw.Funding is still nil and no secret-revealing spend was found,
//     adopting the best historical contract output and inspecting its spend.
func (m *Manager) scanContractForSpentFunding(ctx context.Context, sw *Swap, backend chain.Backend,
	params *chaincfg.Params, broadcastTxID string, utxos []chain.UTXO, haveUTXOs bool) {

	wantPk, err := contractPkScript(sw.Contract, params)
	if err != nil {
		return
	}
	wantPkHex := hex.EncodeToString(wantPk)

	type vinSpend struct {
		txid      string
		confirmed bool
	}
	vinRedeemByOut := make(map[string]vinSpend)
	var candidates []chain.UTXO
	seenTx := make(map[string]bool)
	if txs, err := backend.AddressTxs(ctx, sw.ContractAddr); err == nil {
		for _, tx := range txs {
			// If Esplora included vin scriptSigs, check them directly for the
			// self-authenticating preimage before making any extra RPCs, AND
			// remember which outpoint was redeemed so a dust UTXO cannot keep
			// the swap stuck on the wrong funding output.
			for _, in := range tx.Vin {
				if in.ScriptSigHex == "" {
					continue
				}
				sigBytes, derr := hex.DecodeString(in.ScriptSigHex)
				if derr != nil {
					continue
				}
				if secret, serr := ExtractSecret([][]byte{sigBytes}, sw.SecretHash); serr == nil {
					sw.SecretPublished = true
					if len(sw.Secret) == 0 {
						sw.Secret = secret
						sw.log("SECRET LEARNED from %s: %s -- use it to claim the Zenon leg before that HTLC expires",
							tx.TxID, hex.EncodeToString(secret))
					}
					if in.TxID != "" {
						k := fmt.Sprintf("%s:%d", strings.ToLower(in.TxID), in.Vout)
						vinRedeemByOut[k] = vinSpend{txid: tx.TxID, confirmed: tx.Status.Confirmed}
					}
				}
			}
			for i, out := range tx.Vout {
				if out.Value <= 0 {
					continue
				}
				if strings.EqualFold(out.ScriptPubKey, wantPkHex) ||
					(out.ScriptPubKey == "" && out.ScriptPubKeyAddress == sw.ContractAddr) {
					candidates = append(candidates, chain.UTXO{
						TxID:   tx.TxID,
						Vout:   uint32(i),
						Value:  out.Value,
						Status: tx.Status,
					})
					seenTx[strings.ToLower(tx.TxID)] = true
				}
			}
		}
	}
	if broadcastTxID != "" && !seenTx[strings.ToLower(broadcastTxID)] {
		if raw, err := backend.RawTx(ctx, broadcastTxID); err == nil {
			if tx, derr := DecodeRawTx(raw); derr == nil && strings.EqualFold(tx.TxHash().String(), broadcastTxID) {
				st, _ := backend.TxStatus(ctx, broadcastTxID)
				for i, out := range tx.TxOut {
					if out.Value > 0 && bytes.Equal(out.PkScript, wantPk) {
						candidates = append(candidates, chain.UTXO{
							TxID:   broadcastTxID,
							Vout:   uint32(i),
							Value:  out.Value,
							Status: st,
						})
					}
				}
			}
		}
	}
	if len(candidates) == 0 {
		return
	}

	// Build the prioritized list of non-UTXO candidates (not currently unspent,
	// not already equal to sw.Funding) so our own FundingBroadcast, outputs
	// already matched via Vin, and covering outputs are always checked first.
	var toCheck []chain.UTXO
	for i := range candidates {
		c := candidates[i]
		if haveUTXOs && outpointInUTXOs(&FundingOutput{TxID: c.TxID, Vout: c.Vout}, utxos) {
			continue
		}
		if sw.Funding != nil && sameOutpoint(sw.Funding, &c) {
			continue
		}
		toCheck = append(toCheck, c)
	}
	// Sort highest-priority candidates first: vin-matched > covering > confirmed > broadcast > value.
	for i := 1; i < len(toCheck); i++ {
		for j := i; j > 0; j-- {
			a, b := &toCheck[j], &toCheck[j-1]
			aVin := vinRedeemByOut[fmt.Sprintf("%s:%d", strings.ToLower(a.TxID), a.Vout)].txid != ""
			bVin := vinRedeemByOut[fmt.Sprintf("%s:%d", strings.ToLower(b.TxID), b.Vout)].txid != ""
			aBetter := false
			if aVin != bVin {
				aBetter = aVin
			} else {
				curB := &FundingOutput{TxID: b.TxID, Vout: b.Vout, Value: b.Value, Confirmed: b.Status.Confirmed}
				aBetter = outpointBeats(a, curB, sw.AmountSats, broadcastTxID)
			}
			if !aBetter {
				break
			}
			toCheck[j], toCheck[j-1] = toCheck[j-1], toCheck[j]
		}
	}

	// Inspect up to maxSpentCandidateLookups spent outputs. Adopt a spent
	// secret-revealing output over sw.Funding ONLY if sw.Funding is nil or this
	// candidate genuinely outranks sw.Funding (never letting a small side
	// output displace a live covering funding).
	lookups := 0
	for i := range toCheck {
		c := &toCheck[i]
		k := fmt.Sprintf("%s:%d", strings.ToLower(c.TxID), c.Vout)
		vs, hasVin := vinRedeemByOut[k]
		var (
			spendTxID      string
			spendConfirmed bool
			hasSecret      bool
		)
		if hasVin {
			spendTxID = vs.txid
			spendConfirmed = vs.confirmed
			hasSecret = true
		} else {
			if lookups >= maxSpentCandidateLookups {
				break
			}
			lookups++
			spend, oerr := backend.OutspendOf(ctx, c.TxID, c.Vout)
			if oerr != nil || spend == nil || !spend.Spent || spend.TxID == "" {
				continue
			}
			rawHex, rerr := backend.RawTx(ctx, spend.TxID)
			if rerr != nil {
				continue
			}
			tx, derr := DecodeRawTx(rawHex)
			if derr != nil || !strings.EqualFold(tx.TxHash().String(), spend.TxID) {
				continue
			}
			for _, in := range tx.TxIn {
				if in.PreviousOutPoint.Index != c.Vout ||
					!strings.EqualFold(in.PreviousOutPoint.Hash.String(), c.TxID) {
					continue
				}
				if secret, serr := ExtractSecret([][]byte{in.SignatureScript}, sw.SecretHash); serr == nil {
					sw.SecretPublished = true
					if len(sw.Secret) == 0 {
						sw.Secret = secret
						sw.log("SECRET LEARNED from %s: %s -- use it to claim the Zenon leg before that HTLC expires",
							spend.TxID, hex.EncodeToString(secret))
					}
					spendTxID = spend.TxID
					spendConfirmed = spend.Status.Confirmed
					hasSecret = true
					break
				}
			}
		}
		if !hasSecret {
			continue
		}
		// Only replace sw.Funding if we had none, or this spent output outranks
		// the currently adopted output (e.g. a real 400k funding beating dust,
		// or our FundingBroadcast beating an unconfirmed decoy).
		if sw.Funding == nil || outpointBeats(c, sw.Funding, sw.AmountSats, broadcastTxID) {
			sw.Funding = &FundingOutput{
				TxID:        c.TxID,
				Vout:        c.Vout,
				Value:       c.Value,
				Confirmed:   c.Status.Confirmed,
				BlockHeight: c.Status.BlockHeight,
			}
			sw.RefundTx = nil
			sw.RedeemTx = nil
			sw.State = StateFunded
			sw.log("already-spent funding with matching preimage seen at contract address: "+
				"%s:%d for %d sat (confirmed=%v)",
				c.TxID, c.Vout, c.Value, c.Status.Confirmed)
			if err := bindFunding(ctx, backend, sw, params); err != nil && !errors.Is(err, errFundingMismatch) {
				sw.log("could not read the funding transaction to record what it pays: %v", err)
			}
			if err := m.absorbSpend(ctx, sw, spendTxID, backend, spendConfirmed); err != nil {
				sw.log("could not inspect spending transaction %s: %v", spendTxID, err)
			}
			return
		}
	}

	// Fallback when no unspent output was found at all (e.g. an already-spent
	// refund): adopt the best historical contract output and inspect its spend.
	if sw.Funding == nil {
		if best := pickFunding(candidates, sw.AmountSats, broadcastTxID); best != nil {
			sw.State = StateFunded
			sw.Funding = &FundingOutput{
				TxID:        best.TxID,
				Vout:        best.Vout,
				Value:       best.Value,
				Confirmed:   best.Status.Confirmed,
				BlockHeight: best.Status.BlockHeight,
			}
			sw.log("already-spent funding seen at contract address: %s:%d for %d sat (confirmed=%v)",
				best.TxID, best.Vout, best.Value, best.Status.Confirmed)
			if err := bindFunding(ctx, backend, sw, params); err != nil && !errors.Is(err, errFundingMismatch) {
				sw.log("could not read the funding transaction to record what it pays: %v", err)
			}
			if spend, serr := backend.OutspendOf(ctx, sw.Funding.TxID, sw.Funding.Vout); serr == nil && spend.Spent && spend.TxID != "" {
				if err := m.absorbSpend(ctx, sw, spend.TxID, backend, spend.Status.Confirmed); err != nil {
					sw.log("could not inspect spending transaction %s: %v", spend.TxID, err)
				}
			}
		}
	}
}

// consensusVerifyFlags is the Bitcoin consensus script-verification flag set
// (excluding relay-policy rules such as CLEANSTACK that a miner is allowed to
// waive when mining a non-standard P2SH redeem).
const consensusVerifyFlags = txscript.ScriptBip16 |
	txscript.ScriptVerifyDERSignatures |
	txscript.ScriptStrictMultiSig |
	txscript.ScriptVerifyCheckLockTimeVerify |
	txscript.ScriptVerifyCheckSequenceVerify |
	txscript.ScriptVerifyWitness |
	txscript.ScriptVerifyTaproot

// absorbSpend inspects the transaction that spent the contract output and
// works out whether it was a redeem (in which case it carries the secret) or a
// refund. Before changing swap state it verifies that:
//  1. the decoded transaction's hash matches the named txid,
//  2. an input spends our funding outpoint, and
//  3. that input's script satisfies this swap's contract output script under
//     Bitcoin consensus rules (so a mined non-standard redeem is accepted while
//     a server-forged invalid refund is rejected).
//
// Any self-proving preimage (SHA256(secret) == SecretHash) in the spending
// input is recorded immediately before script execution so a valid secret is
// never discarded.
func (m *Manager) absorbSpend(ctx context.Context, sw *Swap, txid string, backend chain.Backend,
	confirmed bool) error {

	rawHex, err := backend.RawTx(ctx, txid)
	if err != nil {
		return err
	}
	tx, err := DecodeRawTx(rawHex)
	if err != nil {
		return err
	}
	if !strings.EqualFold(tx.TxHash().String(), txid) {
		return fmt.Errorf("the node served transaction %s when asked for %s; ignoring rather than "+
			"acting on it", tx.TxHash().String(), txid)
	}
	// The backend named this transaction as the one that spent our output. Check
	// that it actually does before letting it decide the swap's state: a wrong
	// answer here files a live swap away as settled, which takes it off the
	// active list and stops Refresh looking for the real spend.
	spendIdx := -1
	for i, in := range tx.TxIn {
		if in.PreviousOutPoint.Index == sw.Funding.Vout &&
			strings.EqualFold(in.PreviousOutPoint.Hash.String(), sw.Funding.TxID) {
			spendIdx = i
			break
		}
	}
	if spendIdx < 0 {
		return fmt.Errorf("the node named %s as the spender of %s:%d, but that transaction does "+
			"not spend it; ignoring rather than acting on it",
			txid, sw.Funding.TxID, sw.Funding.Vout)
	}

	// Extract any matching preimage BEFORE checking script validity: a value
	// whose SHA-256 equals SecretHash proves itself cryptographically and must
	// never be thrown away even if script policy flags disagree. Any on-chain
	// redeem carrying the preimage also marks SecretPublished so an initiator
	// whose broadcast reply timed out (or who redeemed from Recover) can still
	// fight a competing refund if the redeem is later replaced.
	secret, secretErr := ExtractSecret([][]byte{tx.TxIn[spendIdx].SignatureScript}, sw.SecretHash)
	if secretErr == nil {
		sw.SecretPublished = true
		if len(sw.Secret) == 0 {
			sw.Secret = secret
			sw.log("SECRET LEARNED from %s: %s -- use it to claim the Zenon leg before that HTLC expires",
				txid, hex.EncodeToString(secret))
		}
	}

	params, err := sw.Params()
	if err != nil {
		return err
	}
	pkScript, err := contractPkScript(sw.Contract, params)
	if err != nil {
		return err
	}
	engine, err := txscript.NewEngine(pkScript, tx, spendIdx, consensusVerifyFlags,
		nil, nil, sw.Funding.Value, nil)
	if err != nil {
		return fmt.Errorf("script engine for spending transaction %s: %w", txid, err)
	}
	if err := engine.Execute(); err != nil {
		return fmt.Errorf("transaction %s does not satisfy this swap's contract script (%w); "+
			"ignoring rather than acting on it", txid, err)
	}

	if !confirmed {
		if st, serr := backend.TxStatus(ctx, txid); serr == nil {
			confirmed = st.Confirmed
		}
	}

	if secretErr != nil {
		// A validly signed refund whose nLockTime is still in the future is
		// non-final and cannot be relayed or mined on Bitcoin yet. Reject it
		// so a dishonest server collaborating with the counterparty cannot mark
		// a live swap refunded before the timelock actually expires.
		if !confirmed && int64(tx.LockTime) > time.Now().Unix() {
			return fmt.Errorf("ignoring non-final unconfirmed refund %s whose locktime %s is still "+
				"in the future", txid, time.Unix(int64(tx.LockTime), 0).UTC().Format(time.RFC3339))
		}
		sw.SpendTxID = txid
		sw.SpendPending = !confirmed
		sw.State = StateRefunded
		if confirmed {
			sw.log("contract output was spent by confirmed refund %s (no preimage revealed)", txid)
		} else {
			sw.log("contract output was spent by unconfirmed refund %s (still in mempool; "+
				"watching until confirmed)", txid)
		}
		return nil
	}

	sw.SpendTxID = txid
	sw.SpendPending = !confirmed
	sw.State = StateRedeemed
	if confirmed {
		sw.log("contract output was redeemed by confirmed transaction %s", txid)
	} else {
		sw.log("contract output was redeemed by unconfirmed transaction %s (watching until confirmed)", txid)
	}
	return nil
}

// SetSecret records a preimage the user observed elsewhere.
//
// When this side sends BTC the counterparty's redeem reveals the preimage on
// Bitcoin and Refresh picks it up. When this side receives BTC they unlock the
// Zenon HTLC instead -- and unlocking deletes the entry, so it cannot be read
// back from getById. Ferry finds it in the unlocking transaction; this is the
// fallback for when that search comes up empty.
//
// Only accepted if it hashes to this swap's secret hash, so a wrong or
// malicious paste cannot get a broken transaction built.
func (m *Manager) SetSecret(id, secretHex string) (*Swap, error) {
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(strings.TrimSpace(secretHex))
	if err != nil {
		return nil, fmt.Errorf("secret must be hex: %w", err)
	}
	if len(secret) != SecretSize {
		return nil, fmt.Errorf("secret must be %d bytes, got %d", SecretSize, len(secret))
	}
	if !bytes.Equal(SHA256(secret), sw.SecretHash) {
		return nil, fmt.Errorf("that preimage hashes to %s, but this swap commits to %s",
			hex.EncodeToString(SHA256(secret)), hex.EncodeToString(sw.SecretHash))
	}
	sw.Secret = secret
	sw.log("secret supplied by hand and verified against the contract's hash")
	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// Archive files a swap away into the history list, or brings it back.
//
// Nothing about it touches the chain or the swap's funds: it only decides which
// of the two lists the swap shows up in.
func (m *Manager) Archive(id string, archived bool) (*Swap, error) {
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	if sw.Archived == archived {
		return sw, nil
	}
	sw.Archived = archived
	if archived {
		sw.log("archived: moved to the history list")
	} else {
		sw.log("un-archived: moved back to the active list")
	}
	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// payoutAddress settles where a spend pays, and refuses to be talked out of it.
//
// Both ways out of the contract pay one address of this user's, chosen when the
// swap was created, and the card says so in as many words: this address and no
// other. Until this, both spend calls took a destination argument that quietly
// won, so that sentence was a description of the usual case rather than a rule.
//
// Bitcoin cannot enforce it. The redeem branch authorises a KEY -- the script
// ends in CHECKSIG against a pubkey hash, with no output constraint anywhere in
// it (see BuildContract) -- so a valid signature is the whole of what a spend
// needs, and it may pay wherever it likes. That is exactly why the refusal has
// to live here: it is the only place both spends pass through, and the call is
// the same call whether it came from a button on the card, from an automatic
// action, or from a console.
//
// The one address a record adopts is its first. A swap restored from an old
// backup carries none, and without one nothing can build a spend at all.
//
// Somebody who genuinely must pay elsewhere is not trapped, and is not meant to
// be: the recovery file exports the key that spends this contract, and building
// that transaction outside this app is the documented way out. What is refused
// is doing it silently, to a swap already committed to an address.
func payoutAddress(sw *Swap, asked string) (string, error) {
	asked = strings.TrimSpace(asked)
	if sw.DestAddr == "" {
		if asked == "" {
			return "", errors.New("a destination address is required")
		}
		return asked, nil
	}
	if asked != "" && asked != sw.DestAddr {
		return "", fmt.Errorf("this swap pays %s, fixed when it was created, and cannot be "+
			"redirected to %s -- both ways out of the contract pay that address and no other. "+
			"To spend these coins somewhere else, export the recovery file and build the "+
			"transaction yourself", sw.DestAddr, asked)
	}
	return sw.DestAddr, nil
}

// saveOutcome records what happened on the chain. A broadcast is not undone
// by a refusal to save it, so a save that finds the record changed in the
// meantime -- a refresh, an archive -- reloads, applies the outcome to the
// record as it now is, and saves that; the concurrent change is kept, the
// outcome is not lost, and the caller gets back the record that was written.
//
// The outcome belongs to one contract and one funding output -- the ones the
// transaction spent. A reloaded record that names a different output or
// contract is a different swap wearing the same id, and the outcome is not
// attached to it; a record that is gone is not brought back. Either way the
// transaction id is in the error, so what happened on the chain is not lost
// with the record.
func (m *Manager) saveOutcome(sw *Swap, txid string, apply func(*Swap)) (*Swap, error) {
	contract, funding := sw.Contract, *sw.Funding
	apply(sw)
	for attempt := 0; ; attempt++ {
		err := m.Store.Save(sw)
		if err == nil {
			return sw, nil
		}
		if !errors.Is(err, ErrStaleWrite) || attempt == 3 {
			return nil, fmt.Errorf("transaction %s was broadcast but could not be recorded: %w", txid, err)
		}
		fresh, lerr := m.Store.Load(sw.ID)
		if lerr != nil {
			return nil, fmt.Errorf("transaction %s was broadcast, but the swap is gone from the "+
				"store and the outcome could not be recorded: %w", txid, lerr)
		}
		if fresh.Funding == nil || fresh.Funding.TxID != funding.TxID || fresh.Funding.Vout != funding.Vout ||
			!bytes.Equal(fresh.Contract, contract) {
			return nil, fmt.Errorf("transaction %s was broadcast, spending %s:%d of contract %s, but the "+
				"swap now names a different funding or contract; the outcome was not recorded on it",
				txid, funding.TxID, funding.Vout, sw.ContractAddr)
		}
		apply(fresh)
		sw = fresh
	}
}

// noBindingNote is logged once while a funding cannot be bound to what it
// pays, which is what holds the pre-signed refund back.
const noBindingNote = "the funding transaction could not be read to confirm the output pays " +
	"this contract, so nothing is built or offered against this funding yet; it is tried again on " +
	"the next refresh"

// bindFunding records, from the funding transaction itself, the script and
// value of the output this swap adopted, and refuses if that script is not
// this swap's contract. The outpoint is the swap's; what it pays is the
// chain's; and a contract that has been swapped out from under a funding --
// a second contract over a session, a record edited by hand -- is caught here,
// before a signature is made over a spend the network would refuse.
//
// Idempotent, and a no-op when the record already carries the script: then
// the comparison alone runs, and needs no chain.
func bindFunding(ctx context.Context, backend chain.Backend, sw *Swap, params *chaincfg.Params) error {
	f := sw.Funding
	if f == nil {
		return nil
	}
	if f.PkScriptHex == "" {
		raw, err := backend.RawTx(ctx, f.TxID)
		if err != nil {
			return fmt.Errorf("fetch funding transaction %s: %w", f.TxID, err)
		}
		tx, err := DecodeRawTx(raw)
		if err != nil {
			return fmt.Errorf("funding transaction %s: %w", f.TxID, err)
		}
		// The transaction served has to be the one asked for. A backend that
		// answers with another -- one paying this contract, say -- would bind
		// the funding to a script the real output does not have.
		if got := tx.TxHash().String(); !strings.EqualFold(got, f.TxID) {
			return fmt.Errorf("the backend served transaction %s when asked for %s", got, f.TxID)
		}
		if uint64(f.Vout) >= uint64(len(tx.TxOut)) {
			return fmt.Errorf("funding transaction %s has no output %d", f.TxID, f.Vout)
		}
		out := tx.TxOut[f.Vout]
		if out.Value != f.Value {
			return fmt.Errorf("funding output %s:%d holds %d sat on the chain, not the %d sat "+
				"this record says", f.TxID, f.Vout, out.Value, f.Value)
		}
		// Recorded only once it is known to be this contract's. A script that
		// was read and does not match must not land on the record: "bound"
		// is what releases the card's actions, and a mismatch is the opposite
		// of bound.
		got := hex.EncodeToString(out.PkScript)
		want, err := contractPkScript(sw.Contract, params)
		if err != nil {
			return err
		}
		if !strings.EqualFold(got, hex.EncodeToString(want)) {
			if !loggedOnce(sw, fundingMismatchNote) {
				sw.log("%s", fundingMismatchNote)
			}
			return fmt.Errorf("%w: the funding output %s:%d pays script %s, which is not this "+
				"swap's contract %s. The contract on the record is not the one that was funded",
				errFundingMismatch, f.TxID, f.Vout, got, sw.ContractAddr)
		}
		f.PkScriptHex = got
	}
	bound, err := f.bindsTo(sw.Contract, params)
	if err != nil {
		return err
	}
	if !bound {
		return fmt.Errorf("the funding output %s:%d pays script %s, which is not this swap's "+
			"contract %s. The contract on the record is not the one that was funded",
			f.TxID, f.Vout, f.PkScriptHex, sw.ContractAddr)
	}
	return nil
}

// errFundingMismatch marks a binding that failed because the chain answered
// and disagreed, as opposed to one that could not be read.
var errFundingMismatch = errors.New("funding pays another script")

// fundingMismatchNote is logged once when the chain says the funding output
// pays something other than this swap's contract: the record and the chain
// disagree about what was funded, and nothing is offered against it.
const fundingMismatchNote = "the funding output pays a script that is NOT this swap's contract. The " +
	"contract on this record is not the one that was funded; nothing is offered against this " +
	"funding. If the contract was replaced, restore the one that was funded from a recovery file"

// Redeem claims a contract by revealing the secret, then broadcasts it.
func (m *Manager) Redeem(ctx context.Context, id, destAddr string) (*Swap, error) {
	return m.RedeemAt(ctx, id, destAddr, 0)
}

// RedeemAt claims a contract (or bumps an unconfirmed redeem via RBF) at an
// optional explicit sat/vB fee rate. When explicitFeeRate <= 0, uses the live
// 3-block estimate (or at least +1 sat/vB above a previous unconfirmed redeem).
func (m *Manager) RedeemAt(ctx context.Context, id, destAddr string, explicitFeeRate float64) (*Swap, error) {
	backend := m.Chain
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	if sw.Leg != LegReceive {
		return nil, errors.New("only the receiving side redeems the Bitcoin contract")
	}
	if sw.Funding == nil {
		return nil, errors.New("no funding output has been seen yet; refresh first")
	}
	if (sw.State == StateRedeemed || sw.State == StateRefunded) && !sw.SpendPending {
		return nil, fmt.Errorf("this swap's Bitcoin output is already spent (%s)", sw.State)
	}
	if len(sw.Secret) == 0 {
		return nil, errors.New("the secret is not known yet, so this contract cannot be redeemed")
	}
	// A redeem publishes the secret. When the secret is this side's own -- the
	// initiator's, generated here and so far nowhere else -- publishing it is
	// what lets the counterparty open the Zenon HTLC this user locked for them.
	// Against a contract holding less than was agreed, that is the whole Zenon
	// leg exchanged for a partial payment of BTC whose size the counterparty
	// chose. So it is refused here, whoever asked: the card withholds the button
	// on the same rule, and Auto Mode goes no further. Refresh keeps looking for
	// a single output that covers the amount and switches to one when it
	// appears; several short outputs are never added together.
	//
	// The participant's redeem is the opposite case and is not held: their
	// secret came off the counterparty's Zenon unlock and is public already, so
	// taking whatever the contract holds costs nothing further.
	// Refuse to reveal an initiator's private secret into a mempool race
	// against the counterparty's pending refund ONLY when this side has NEVER
	// published the secret yet. If we already broadcast a redeem (even if it
	// was evicted or replaced by their refund), the secret is already public
	// and fighting the refund with a higher-fee redeem is the only way to save
	// the Bitcoin leg.
	if sw.RedeemRevealsSecret() && !sw.SecretPublished && sw.State == StateRefunded {
		return nil, errors.New("refusing to broadcast a secret-revealing redeem against the " +
			"counterparty's pending refund: if their refund confirms first, your secret is public " +
			"and they can claim your Zenon HTLC as well. Let their refund confirm and reclaim your " +
			"Zenon HTLC after expiry")
	}
	if sw.RedeemHeldForShortFunding() {
		return nil, fmt.Errorf("the contract holds %d sat but %d sat was agreed, and redeeming "+
			"it would publish your secret -- which is what lets the counterparty unlock the "+
			"Zenon leg you lock for them, in full, against a payment they chose to leave "+
			"short. What clears this is a single payment of the full amount (Refresh keeps "+
			"looking for one; smaller payments are not added together). Do not create your "+
			"Zenon HTLC against this funding. If you decide to take the partial payment "+
			"anyway, do it only once your Zenon HTLC has expired and been reclaimed, or was "+
			"never created: the Recover page builds that redeem from this swap's recovery "+
			"file, and broadcasting it publishes the secret",
			sw.Funding.Value, sw.AmountSats)
	}
	destAddr, err = payoutAddress(sw, destAddr)
	if err != nil {
		return nil, err
	}
	if now := time.Now().Unix(); now >= sw.LockTime {
		sw.log("WARNING: redeeming after the timelock at %s. The counterparty can broadcast "+
			"their refund now, so this is a race -- if it loses, treat the Bitcoin leg as gone.",
			time.Unix(sw.LockTime, 0).UTC().Format(time.RFC3339))
	}
	params, err := sw.Params()
	if err != nil {
		return nil, err
	}
	// The output being spent must be an output of THIS contract, as the chain
	// says, not as the record does. A chain that cannot say is a refusal: a
	// redeem is the transaction that publishes the secret.
	if err := bindFunding(ctx, backend, sw, params); err != nil {
		return nil, fmt.Errorf("not redeeming: %w", err)
	}
	feeRate := explicitFeeRate
	if feeRate <= 0 {
		var ferr error
		feeRate, ferr = backend.FeeRate(ctx, 3)
		if ferr != nil || feeRate <= 0 {
			feeRate = 2.0
		}
	}
	var prevRedeem *SpendResult
	bumping := sw.State == StateRedeemed && sw.SpendPending
	if bumping {
		if sw.RedeemTx != nil && sw.RedeemTx.VSize > 0 {
			prevRedeem = sw.RedeemTx
		} else if sw.SpendTxID != "" {
			prevRedeem = observedSpendBaseline(ctx, backend, sw.SpendTxID, sw.Funding.Value)
		}
		bumping = prevRedeem != nil && prevRedeem.VSize > 0
	}
	if bumping {
		minBump := minBumpRate(prevRedeem, prevRedeem.VSize)
		if explicitFeeRate > 0 {
			if explicitFeeRate < minBump {
				prevRate := float64(prevRedeem.Fee) / float64(prevRedeem.VSize)
				return nil, fmt.Errorf("replacement fee rate %.2f sat/vB must beat the previous "+
					"unconfirmed redeem (%d sat, %.2f sat/vB) by at least 1 sat/vB (use at least %.2f sat/vB)",
					explicitFeeRate, prevRedeem.Fee, prevRate, minBump)
			}
		} else if feeRate < minBump {
			feeRate = minBump
		}
	}
	spend, err := BuildRedeem(sw.Contract, *sw.Funding, sw.Key, sw.Secret, destAddr, feeRate, params)
	if err != nil {
		// On an automatic initial redeem of a small output during a fee spike,
		// cap the fee down to the 25% share ceiling (or 1 sat/vB) rather than
		// failing and stranding a participant before timelock expiry.
		if explicitFeeRate <= 0 && !bumping {
			if fallbackRate := autoShareCappedRate(sw.Funding.Value, sw.Contract, destAddr, sw.Secret, 0, params); fallbackRate > 0 {
				if cappedSpend, cerr := BuildRedeem(sw.Contract, *sw.Funding, sw.Key, sw.Secret, destAddr, fallbackRate, params); cerr == nil {
					sw.log("live fee estimate (%.2f sat/vB) could not build redeem (%v); broadcasting at "+
						"%.2f sat/vB (%d sat fee) — bump manually if needed", feeRate, err, fallbackRate, cappedSpend.Fee)
					feeRate = fallbackRate
					spend = cappedSpend
					err = nil
				}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if bumping && spend.Fee < prevRedeem.Fee+int64(spend.VSize) {
		needed := minBumpRate(prevRedeem, spend.VSize)
		if explicitFeeRate > 0 {
			return nil, fmt.Errorf("replacement fee %d sat (%.2f sat/vB) must beat the previous "+
				"unconfirmed redeem (%d sat) by at least %d sat (use at least %.2f sat/vB)",
				spend.Fee, explicitFeeRate, prevRedeem.Fee, spend.VSize, needed)
		}
		feeRate = needed
		spend, err = BuildRedeem(sw.Contract, *sw.Funding, sw.Key, sw.Secret, destAddr, feeRate, params)
		if err != nil {
			return nil, err
		}
	}
	if explicitFeeRate <= 0 && exceedsAutoFeeShare(spend.Fee, sw.Funding.Value) {
		if !bumping {
			// Cap the automatic fee down to <= 25% of the funding value (or
			// minRelayFeeRate if even 1 sat/vB exceeds 25%) and broadcast, so
			// small swaps are never stranded while absurd server quotes are
			// prevented from draining the output.
			cappedRate := capFeeRateForShare(sw.Funding.Value, spend.VSize)
			if cappedRate == 0 {
				cappedRate = minRelayFeeRate
			}
			if cappedSpend, cerr := BuildRedeem(sw.Contract, *sw.Funding, sw.Key, sw.Secret, destAddr, cappedRate, params); cerr == nil {
				sw.log("automatic fee at %.2f sat/vB (%d sat) exceeded 25%% of the %d sat output; "+
					"capped to %.2f sat/vB (%d sat) — enter an explicit fee rate to bump higher",
					feeRate, spend.Fee, sw.Funding.Value, cappedRate, cappedSpend.Fee)
				feeRate = cappedRate
				spend = cappedSpend
			}
		} else {
			return nil, fmt.Errorf("refusing automatic replacement fee of %d sat (%.1f%% of the %d sat funding at %.2f sat/vB); "+
				"enter an explicit fee rate if you intend to pay that much",
				spend.Fee, float64(spend.Fee)*100/float64(sw.Funding.Value), sw.Funding.Value, feeRate)
		}
	}
	if _, err := backend.Broadcast(ctx, spend.RawHex); err != nil {
		return nil, fmt.Errorf("broadcast redeem: %w", err)
	}
	// Always store our locally computed transaction hash rather than trusting
	// whatever string the broadcast endpoint echoed back.
	txid := spend.TxID
	// From here the chain has the transaction, whatever the store says. Keep
	// SpendPending=true until Refresh observes a confirmation so a stuck redeem
	// stays monitored, key-protected, and fee-bumpable.
	return m.saveOutcome(sw, txid, func(s *Swap) {
		s.RedeemTx = spend
		s.State = StateRedeemed
		s.SpendTxID = txid
		s.SpendPending = true
		s.SecretPublished = true
		// Record the address a keyless old backup was just given, so the swap
		// names what it actually paid. payoutAddress has already refused
		// anything that disagrees with an address the record held, so this
		// only ever fills a gap.
		if s.DestAddr == "" {
			s.DestAddr = destAddr
		}
		if bumping {
			s.log("broadcast replacement redeem to %s in %s (%d sat after a %d sat fee at %.2f sat/vB; "+
				"waiting for confirmation)", destAddr, txid, spend.Value, spend.Fee, feeRate)
		} else {
			s.log("redeemed to %s in %s (%d sat after a %d sat fee; waiting for confirmation)",
				destAddr, txid, spend.Value, spend.Fee)
		}
	})
}

// Refund broadcasts the timelocked reclaim. It rebuilds the transaction at
// current fast fee rates whenever the market exceeds the pre-signed refund's
// fee rate (keeping the pre-signed refund for offline recovery), and lets the
// user bump the fee until the refund confirms.
func (m *Manager) Refund(ctx context.Context, id, destAddr string) (*Swap, error) {
	return m.RefundAt(ctx, id, destAddr, 0)
}

// RefundAt broadcasts the timelocked reclaim (or bumps an unconfirmed refund
// via RBF) at an optional explicit sat/vB fee rate.
func (m *Manager) RefundAt(ctx context.Context, id, destAddr string, explicitFeeRate float64) (*Swap, error) {
	backend := m.Chain
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	if sw.Leg != LegSend {
		return nil, errors.New("only the side that funded the contract can refund it")
	}
	if sw.Funding == nil {
		return nil, errors.New("no funding output has been seen yet; refresh first")
	}
	if (sw.State == StateRedeemed || sw.State == StateRefunded) && !sw.SpendPending {
		return nil, fmt.Errorf("this swap's Bitcoin output is already spent (%s)", sw.State)
	}
	if now := time.Now().Unix(); now < sw.LockTime {
		return nil, fmt.Errorf("the timelock does not expire until %s (%s from now)",
			time.Unix(sw.LockTime, 0).UTC().Format(time.RFC3339),
			time.Until(time.Unix(sw.LockTime, 0)).Truncate(time.Second))
	}

	destAddr, err = payoutAddress(sw, destAddr)
	if err != nil {
		return nil, err
	}
	params, err := sw.Params()
	if err != nil {
		return nil, err
	}
	// Bound before anything is broadcast -- the pre-signed refund included,
	// because it may have been signed by a release that did not bind, over a
	// contract a session has since replaced.
	if err := bindFunding(ctx, backend, sw, params); err != nil {
		return nil, fmt.Errorf("not refunding: %w", err)
	}

	// Compare the pre-signed refund's fee rate against a current fast (3-block)
	// estimate so a refund signed at funding time does not sit unconfirmed past
	// the counterparty's Zenon expiry. When bumping an already-broadcast
	// unconfirmed refund, always satisfy BIP125's +1 sat/vB incremental rule.
	var (
		prevRate   float64
		prevRefund *SpendResult
	)
	if sw.RefundTx != nil && sw.RefundTx.VSize > 0 {
		prevRefund = sw.RefundTx
		prevRate = float64(sw.RefundTx.Fee) / float64(sw.RefundTx.VSize)
	}
	bumping := sw.State == StateRefunded && sw.SpendPending
	if bumping {
		if prevRefund == nil && sw.SpendTxID != "" {
			if obs := observedSpendBaseline(ctx, backend, sw.SpendTxID, sw.Funding.Value); obs != nil {
				prevRefund = obs
				prevRate = float64(obs.Fee) / float64(obs.VSize)
			}
		}
		bumping = prevRefund != nil && prevRefund.VSize > 0
	}

	var (
		spend   *SpendResult
		feeRate float64
	)
	if bumping {
		minBump := minBumpRate(prevRefund, prevRefund.VSize)
		if explicitFeeRate > 0 {
			if explicitFeeRate < minBump {
				return nil, fmt.Errorf("replacement fee rate %.2f sat/vB must beat the previous "+
					"unconfirmed refund (%d sat, %.2f sat/vB) by at least 1 sat/vB (use at least %.2f sat/vB)",
					explicitFeeRate, prevRefund.Fee, prevRate, minBump)
			}
			feeRate = explicitFeeRate
		} else {
			liveRate, ferr := backend.FeeRate(ctx, 3)
			if ferr != nil || liveRate < minBump {
				feeRate = minBump
			} else {
				feeRate = liveRate
			}
		}
		spend, err = BuildRefund(sw.Contract, *sw.Funding, sw.Key, destAddr, feeRate, params)
		if err != nil {
			return nil, err
		}
		if spend.Fee < prevRefund.Fee+int64(spend.VSize) {
			needed := minBumpRate(prevRefund, spend.VSize)
			if explicitFeeRate > 0 {
				return nil, fmt.Errorf("replacement fee %d sat (%.2f sat/vB) must beat the previous "+
					"unconfirmed refund (%d sat) by at least %d sat (use at least %.2f sat/vB)",
					spend.Fee, explicitFeeRate, prevRefund.Fee, spend.VSize, needed)
			}
			feeRate = needed
			spend, err = BuildRefund(sw.Contract, *sw.Funding, sw.Key, destAddr, feeRate, params)
			if err != nil {
				return nil, err
			}
		}
		if explicitFeeRate <= 0 && exceedsAutoFeeShare(spend.Fee, sw.Funding.Value) {
			return nil, fmt.Errorf("refusing automatic replacement fee of %d sat (%.1f%% of the %d sat funding at %.2f sat/vB); "+
				"enter an explicit fee rate if you intend to pay that much",
				spend.Fee, float64(spend.Fee)*100/float64(sw.Funding.Value), sw.Funding.Value, feeRate)
		}
	} else if explicitFeeRate > 0 {
		feeRate = explicitFeeRate
		spend, err = BuildRefund(sw.Contract, *sw.Funding, sw.Key, destAddr, feeRate, params)
		if err != nil {
			return nil, err
		}
	} else {
		liveRate, ferr := backend.FeeRate(ctx, 3)
		switch {
		case sw.RefundTx == nil:
			if ferr != nil || liveRate <= 0 {
				feeRate = 2.0
			} else {
				feeRate = liveRate
			}
			spend, err = BuildRefund(sw.Contract, *sw.Funding, sw.Key, destAddr, feeRate, params)
			if err != nil || exceedsAutoFeeShare(spend.Fee, sw.Funding.Value) {
				cappedRate := autoShareCappedRate(sw.Funding.Value, sw.Contract, destAddr, nil, sw.LockTime, params)
				if cappedRate > 0 {
					if cappedSpend, cerr := BuildRefund(sw.Contract, *sw.Funding, sw.Key, destAddr, cappedRate, params); cerr == nil {
						sw.log("automatic refund at %.2f sat/vB exceeded 25%% or dust; broadcasting at %.2f sat/vB "+
							"(%d sat fee) — enter an explicit fee rate to bump higher", feeRate, cappedRate, cappedSpend.Fee)
						feeRate = cappedRate
						spend = cappedSpend
						err = nil
					}
				}
				if err != nil {
					return nil, err
				}
			}
		case ferr == nil && liveRate > prevRate:
			candidate, berr := BuildRefund(sw.Contract, *sw.Funding, sw.Key, destAddr, liveRate, params)
			if berr != nil {
				sw.log("live fee estimate (%.2f sat/vB) cannot rebuild refund (%v); falling back to "+
					"pre-signed refund at %.2f sat/vB", liveRate, berr, prevRate)
				spend = sw.RefundTx
				feeRate = prevRate
			} else if exceedsAutoFeeShare(candidate.Fee, sw.Funding.Value) {
				sw.log("live fee estimate (%.2f sat/vB) would pay %d sat (%.1f%% of the %d sat funding); "+
					"falling back to pre-signed refund at %.2f sat/vB (bump manually if needed)",
					liveRate, candidate.Fee, float64(candidate.Fee)*100/float64(sw.Funding.Value),
					sw.Funding.Value, prevRate)
				spend = sw.RefundTx
				feeRate = prevRate
			} else {
				spend = candidate
				feeRate = liveRate
			}
		default:
			spend = sw.RefundTx
			feeRate = prevRate
		}
	}

	if _, err := backend.Broadcast(ctx, spend.RawHex); err != nil {
		// CHECKLOCKTIMEVERIFY is evaluated against the block's median time
		// past, which trails real time by roughly an hour, so a refund
		// broadcast the moment the wall clock passes the locktime is normal to
		// see bounced. Saying so turns a confusing rejection into a wait.
		return nil, fmt.Errorf("broadcast refund: %w (if this says non-final, the locktime has "+
			"passed on your clock but not yet in the chain's median time past, which trails "+
			"real time by about an hour -- retry shortly)", err)
	}
	// Always store our locally computed transaction hash rather than trusting
	// whatever string the broadcast endpoint echoed back.
	txid := spend.TxID
	return m.saveOutcome(sw, txid, func(s *Swap) {
		s.RefundTx = spend
		s.State = StateRefunded
		s.SpendTxID = txid
		s.SpendPending = true
		if s.DestAddr == "" && destAddr != "" {
			s.DestAddr = destAddr
		}
		if bumping {
			s.log("broadcast replacement refund in %s (%d sat after a %d sat fee at %.2f sat/vB; "+
				"waiting for confirmation)", txid, spend.Value, spend.Fee, feeRate)
		} else {
			s.log("refunded in %s (%d sat after a %d sat fee at %.2f sat/vB; waiting for confirmation)",
				txid, spend.Value, spend.Fee, feeRate)
		}
	})
}

// minBumpRate returns the smallest sat/vB fee rate (rounded up to 0.01 sat/vB)
// whose feeFor(rate, vsize) satisfies BIP125's incremental relay fee rule
// (newFee >= prev.Fee + vsize) against Bitcoin Core's default 1 sat/vB floor.
// Clamped at maxFeeRate so corrupt or extreme stored fees can never hang.
func minBumpRate(prev *SpendResult, vsize int) float64 {
	if vsize <= 0 && prev != nil {
		vsize = prev.VSize
	}
	if prev == nil || vsize <= 0 || prev.Fee < 0 {
		return 2.0
	}
	needFee := prev.Fee + int64(vsize)
	if needFee < prev.Fee { // int64 overflow on corrupt record
		return float64(maxFeeRate)
	}
	rate := math.Ceil(float64(needFee)/float64(vsize)*100) / 100
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate >= float64(maxFeeRate) {
		return float64(maxFeeRate)
	}
	for rate < float64(maxFeeRate) && feeFor(rate, vsize) < needFee {
		rate = math.Round((rate+0.01)*100) / 100
	}
	if rate > float64(maxFeeRate) {
		return float64(maxFeeRate)
	}
	return rate
}

// exceedsAutoFeeShare reports whether a fee chosen from a server-supplied
// estimate consumes more than 25% of the funding value.
func exceedsAutoFeeShare(fee, fundingValue int64) bool {
	return fundingValue > 0 && fee*4 > fundingValue
}

// capFeeRateForShare returns the highest sat/vB rate (at least minRelayFeeRate)
// whose fee stays within 25% of fundingValue, or 0 if even 1 sat/vB exceeds it.
func capFeeRateForShare(fundingValue int64, vsize int) float64 {
	budget := fundingValue / 4
	if budget <= 0 || vsize <= 0 {
		return 0
	}
	rate := math.Floor(float64(budget)/float64(vsize)*100) / 100
	if rate > float64(maxFeeRate) {
		rate = float64(maxFeeRate)
	}
	for rate >= minRelayFeeRate && feeFor(rate, vsize) > budget {
		rate = math.Round((rate-0.01)*100) / 100
	}
	if rate < minRelayFeeRate {
		return 0
	}
	return rate
}

// autoShareCappedRate computes a safe fallback rate (at most 25% of funding,
// or minRelayFeeRate if even 1 sat/vB exceeds 25%) for an automatic initial
// spend when a live fee estimate hits dust or exceeds the 25% share cap.
func autoShareCappedRate(fundingValue int64, contract []byte, destAddr string, secret []byte,
	locktime int64, params *chaincfg.Params) float64 {

	destScript, err := addressScript(destAddr, params)
	if err != nil {
		return 0
	}
	vsize, err := spendVSize(contract, destScript, secret, locktime)
	if err != nil || vsize <= 0 {
		return 0
	}
	if r := capFeeRateForShare(fundingValue, vsize); r > 0 {
		return r
	}
	return minRelayFeeRate
}

// observedSpendBaseline derives a previous spend's fee and vsize from its raw
// transaction on chain when a local RedeemTx/RefundTx record is absent.
func observedSpendBaseline(ctx context.Context, backend chain.Backend, txid string, fundingValue int64) *SpendResult {
	rawHex, err := backend.RawTx(ctx, txid)
	if err != nil {
		return nil
	}
	tx, err := DecodeRawTx(rawHex)
	if err != nil || !strings.EqualFold(tx.TxHash().String(), txid) {
		return nil
	}
	var outSum int64
	for _, out := range tx.TxOut {
		outSum += out.Value
	}
	fee := fundingValue - outSum
	vsize := mempoolVSize(tx)
	if fee <= 0 || vsize <= 0 {
		return nil
	}
	return &SpendResult{TxID: txid, Fee: fee, VSize: vsize, Value: outSum}
}

// zenonVerifyParams builds the expectations this swap has of its Zenon HTLC.
//
// Everything role-dependent lives here, because each of these inverts between
// the two directions and getting one backwards either rejects a sound swap or
// accepts an unsound one:
//
//   - who may unlock, and who may reclaim, swap over with who created the HTLC;
//   - which side of the Bitcoin locktime the Zenon expiry must fall on depends
//     on which leg is the initiator's, not on which way the coins move.
func zenonVerifyParams(sw *Swap) znn.VerifyParams {
	want := znn.VerifyParams{
		SecretHashHex: hex.EncodeToString(sw.SecretHash),
		MinRemaining:  MinLegRemaining,
		// The agreed token, never the one the entry happens to name. Checking
		// the amount without it means checking that some quantity of SOMETHING
		// is locked, which a counterparty satisfies by issuing their own token.
		ExpectTokenStandard: sw.Zenon.AgreedToken(),
	}
	// Checking "recipient is me" against an HTLC this user created themselves
	// would fail every time, and would skip the check that actually matters
	// there: that it pays the counterparty.
	if sw.ZenonHtlcIsOurs() {
		want.ExpectRecipient = sw.Zenon.PeerAddress
		want.ExpectSender = sw.Zenon.SelfAddress
	} else {
		want.ExpectRecipient = sw.Zenon.SelfAddress
		want.ExpectSender = sw.Zenon.PeerAddress
	}
	// Terms never recorded cannot be checked, and a check that cannot run must
	// not read as one that passed. See Swap.MissingZenonTerms.
	want.MissingTerms = missingReasons(sw.MissingZenonTerms())
	// The initiator's leg must expire LAST, or one party can wait out a chain and
	// still act on the other. A blanket rule that Zenon expires first would reject
	// every swap in which Zenon is the initiating side. Only meaningful once the
	// Bitcoin contract exists.
	if len(sw.Contract) > 0 && sw.LockTime > 0 {
		gap := int64(MinLegGap / time.Second)
		if sw.ZenonLegIsInitiators() {
			want.MinExpiration = sw.LockTime + gap
		} else {
			want.MaxExpiration = sw.LockTime - gap
		}
	}
	return want
}

// zenonExpectations is zenonVerifyParams with the two things only a node can
// supply filled in: the chain's own clock, and the agreed amount in base units.
// One function rather than a step inside VerifyZenon because the search below
// verifies candidates through exactly the same expectations -- a shortlist held
// to laxer terms would be a way of accepting an HTLC by not typing it in.
func (m *Manager) zenonExpectations(ctx context.Context, sw *Swap) znn.VerifyParams {
	want := zenonVerifyParams(sw)
	// The contract compares expirationTime against momentum time, so the expiry
	// checks have to use the chain's clock rather than this machine's.
	if mom, merr := m.Znn.FrontierMomentum(ctx); merr == nil {
		want.Now = mom.Timestamp
	} else {
		want.Now = time.Now().Unix()
		sw.log("could not read the Zenon frontier momentum (%v); using local time for the expiry check", merr)
	}
	// The agreed amount is the decimal string the user typed and the node reports
	// base units. Convert with the decimals of the token that was AGREED, not the
	// one the entry names -- that is the counterparty's choice, and can be a token
	// they issued this morning. Every failure sets AmountUncheckable rather than
	// leaving MinAmount nil, so a comparison that did not run cannot come back as
	// a matching amount.
	// A missing or zero amount is already among MissingTerms; only a real one
	// is converted.
	if amount := strings.TrimSpace(sw.Zenon.AmountDisplay); amount != "" && !zeroAmount(amount) {
		agreed := sw.Zenon.AgreedToken()
		if tok, terr := m.Znn.GetToken(ctx, agreed); terr != nil {
			want.AmountUncheckable = fmt.Sprintf("could not read token %s from the node: %v",
				agreed, terr)
		} else if amt, cerr := decimalToBaseUnits(sw.Zenon.AmountDisplay, tok.Decimals); cerr != nil {
			want.AmountUncheckable = fmt.Sprintf("the agreed amount %q could not be interpreted: %v",
				sw.Zenon.AmountDisplay, cerr)
		} else {
			want.MinAmount = amt
		}
	}
	return want
}

// SetZenonTerms completes the Zenon terms a swap was created without: this
// user's own address, the counterparty's, the agreed amount. Each can be SET
// where it is blank and never changed where it is not -- they are terms of the
// trade, and a term that can be edited after the fact is one that can be
// edited to match whatever the counterparty locked. Filling one in resets the
// leg's verification, because a verdict reached against fewer terms is not a
// verdict against these.
//
// Values that equal what is already recorded are accepted silently, so a page
// that submits the whole form need not work out which fields it changed.
func (m *Manager) SetZenonTerms(ctx context.Context, id, self, peer, amount string) (*Swap, error) {
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, err
	}
	self, peer, amount = strings.TrimSpace(self), strings.TrimSpace(peer), strings.TrimSpace(amount)
	// A recorded zero is no amount: the rule that refuses to verify against it
	// also has to let it be repaired, or the record is stuck.
	if zeroAmount(strings.TrimSpace(sw.Zenon.AmountDisplay)) {
		sw.Zenon.AmountDisplay = ""
	}
	changed := false
	set := func(name string, current *string, value string, check func(string) error) error {
		if value == "" || strings.EqualFold(*current, value) {
			return nil
		}
		if *current != "" {
			return fmt.Errorf("%s is already %s on this swap and cannot be changed to %s: it is a "+
				"term of the trade. To trade on different terms, create a new swap", name, *current, value)
		}
		if err := check(value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		*current = value
		changed = true
		sw.log("%s set to %s", name, value)
		return nil
	}
	// An amount becomes immutable the moment it is recorded, so everything
	// that would make it unusable is checked first: the shape, that it is more
	// than nothing, and that the agreed token can represent it -- which needs
	// the token's decimals from a node, and without a node is a refusal.
	isAmount := func(v string) error {
		if err := canonicalZenonAmount(v); err != nil {
			return err
		}
		if zeroAmount(v) {
			return fmt.Errorf("%q is zero, and a lower bound of zero is no lower bound", v)
		}
		if m.Znn == nil {
			return errors.New("the amount's precision has to be checked against the agreed token, " +
				"which needs a Zenon node: set one under Nodes and try again")
		}
		tok, err := m.Znn.GetToken(ctx, sw.Zenon.AgreedToken())
		if err != nil {
			return fmt.Errorf("could not read token %s from the node to check the amount's "+
				"precision: %w", sw.Zenon.AgreedToken(), err)
		}
		if _, err := decimalToBaseUnits(v, tok.Decimals); err != nil {
			return fmt.Errorf("%s cannot be locked in %s: %w", v, tok.Symbol, err)
		}
		return nil
	}
	isAddress := func(v string) error { _, err := znn.ParseAddress(v); return err }
	if err := set("your Zenon address", &sw.Zenon.SelfAddress, self, isAddress); err != nil {
		return nil, err
	}
	if err := set("the counterparty's Zenon address", &sw.Zenon.PeerAddress, peer, isAddress); err != nil {
		return nil, err
	}
	if err := set("the agreed Zenon amount", &sw.Zenon.AmountDisplay, amount, isAmount); err != nil {
		return nil, err
	}
	if changed && sw.Zenon.HtlcID != "" {
		sw.Zenon.Verified = false
		sw.Zenon.VerifyError = ""
		sw.Zenon.VerifyPending = false
		sw.log("the Zenon terms changed, so HTLC %s must be verified again", sw.Zenon.HtlcID)
	}
	if !changed {
		return sw, nil
	}
	if err := m.Store.Save(sw); err != nil {
		return nil, err
	}
	return sw, nil
}

// VerifyZenon fetches this swap's Zenon HTLC -- the counterparty's when they
// send ZNN, this user's own when they do -- and checks it against the terms the
// swap already committed to on the Bitcoin side. This is the check most worth
// running against a node you picked yourself: it is the one place a lying node
// could tell you an unsafe HTLC is fine.
func (m *Manager) VerifyZenon(ctx context.Context, id, htlcID string) (*Swap, *znn.HtlcInfo, error) {
	client := m.Znn
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, nil, err
	}
	if client == nil {
		return nil, nil, errors.New("no Zenon node is set. Open Node settings and give this " +
			"browser a Zenon JSON-RPC URL it can reach")
	}
	htlcID = strings.TrimSpace(htlcID)
	if htlcID == "" {
		return nil, nil, errors.New("a Zenon HTLC id is required")
	}
	info, err := client.GetHtlcByID(ctx, htlcID)
	if err != nil {
		// "data non existent" is two opposite pieces of news wearing one error.
		// The contract deletes an entry when it is unlocked or reclaimed, so a
		// missing id means either that it was never there, or that the swap
		// worked. The ledger can tell them apart, because the id is the hash of
		// the transaction that created it.
		fate := client.WhatHappenedTo(ctx, htlcID)
		if fate.Existed {
			// It ran to completion. If it was unlocked, the preimage is public
			// in the unlocking transaction, and finding it is worth far more to
			// this user than the verification they asked for.
			if len(sw.Secret) == 0 && sw.SecretArrivesOnZenon() && sw.Zenon.PeerAddress != "" {
				if secret, ferr := client.FindPreimage(ctx, sw.Zenon.PeerAddress, sw.SecretHash,
					preimageSearchPages, preimageSearchPageSize); ferr == nil {
					sw.Secret = secret
					sw.Zenon.HtlcID = htlcID
					sw.Zenon.UnlockSeen = true
					sw.log("Zenon HTLC %s is gone from the contract because it was unlocked; the "+
						"preimage was read out of that transaction and checked against this "+
						"swap's hash: %s", htlcID, hex.EncodeToString(secret))
					if serr := m.Store.Save(sw); serr != nil {
						return nil, nil, serr
					}
					return sw, nil, fmt.Errorf("%s The preimage has been recovered and saved to "+
						"this swap -- you can redeem the Bitcoin contract now.", fate.Explanation)
				}
			}
		}
		return nil, nil, fmt.Errorf("%w. %s", err, fate.Explanation)
	}

	want := m.zenonExpectations(ctx, sw)
	want.ExpectID = htlcID

	verr := client.Verify(info, want)

	// Whether this answer is news, decided BEFORE the record is updated with it.
	// A leg awaiting a verdict is re-read on a timer and one arriving over a
	// session is verified on every delivery, so without this a swap accumulates a
	// page of the event that happened once.
	//
	// The verdict alone decides that, and not whether the leg was pending: a
	// refusal that keeps its pending flag (below) is re-read every minute, and
	// reading "FAILED verification" as news each time would write the same line
	// into the log until the node came back.
	repeat := sw.Zenon.HtlcID == htlcID &&
		sw.Zenon.Verified == (verr == nil) &&
		(verr == nil || sw.Zenon.VerifyError == verr.Error())

	// What the entry says is recorded for display either way -- the card needs it
	// to explain a rejection -- but the agreed terms are never overwritten by the
	// observed ones. TokenStandard in particular is a term of the trade, and
	// adopting whatever the counterparty locked is exactly what would make a
	// re-verification of a rejected HTLC pass.
	sw.Zenon.HtlcID = htlcID
	sw.Zenon.ObservedToken = info.TokenStandard
	sw.Zenon.ObservedHashLocked = info.HashLocked
	sw.Zenon.ExpirationTime = info.ExpirationTime
	sw.Zenon.HashType = info.HashType
	sw.Zenon.KeyMaxSize = info.KeyMaxSize
	sw.Zenon.Amount = info.Amount

	// The entry was read off the chain, so a verdict about it replaces a pending
	// one -- unless the refusal was made entirely of checks that could not be
	// RUN, which is not a verdict at all. That distinction is load-bearing well
	// beyond the badge on the card: `verified` is what releases the HTLC id to
	// the counterparty over a session, and what lets autopilot fund the
	// participant's leg. Recording a node's bad minute as an answer stops both
	// permanently, on a swap where nothing is actually wrong, and the only way
	// out is somebody noticing and pressing Send by hand.
	sw.Zenon.VerifyPending = verr != nil && znn.CheckIncomplete(verr)
	if verr != nil {
		sw.Zenon.Verified = false
		sw.Zenon.VerifyError = verr.Error()
		if !repeat {
			sw.log("Zenon HTLC %s FAILED verification: %v", htlcID, verr)
		}
	} else {
		sw.Zenon.Verified = true
		sw.Zenon.VerifyError = ""
		if !repeat {
			sw.log("Zenon HTLC %s verified: hashlock, parties, amount and expiry all match (it is the %s leg)",
				htlcID, legOwner(sw.ZenonLegIsInitiators()))
		}
	}
	if err := m.Store.Save(sw); err != nil {
		return nil, nil, err
	}
	return sw, info, verr
}

// How far back to look for the create this swap is waiting for. A counterparty
// creates their HTLC as part of the swap in progress, so it is among the most
// recent things their address has done.
const (
	htlcSearchPages    = 10
	htlcSearchPageSize = 50
)

// FindZenonHtlc locates this swap's Zenon HTLC without anybody typing its id.
//
// The id is the hash of the transaction that created the entry, so it cannot be
// derived -- but it can be found: the creating address is known, every create is
// a send to the HTLC contract, and its arguments carry the 32-byte hashlock
// verbatim. Every candidate then goes through the same Verify as an id typed in
// by hand, and a failure keeps its reason -- a create with the right hashlock
// and the wrong amount is a swap being short-changed, not a swap that has not
// started. The newest passing candidate wins.
func (m *Manager) FindZenonHtlc(ctx context.Context, id string) (*Swap, *znn.HtlcInfo, error) {
	sw, err := m.Store.Load(id)
	if err != nil {
		return nil, nil, err
	}
	client := m.Znn
	if client == nil {
		return nil, nil, errors.New("no Zenon node is set. Open Node settings and give this " +
			"browser a Zenon JSON-RPC URL it can reach")
	}
	// Whoever sends the ZNN creates the HTLC, which is the same question
	// ZenonHtlcIsOurs answers for every other decision on this leg.
	creator := sw.Zenon.PeerAddress
	if sw.ZenonHtlcIsOurs() {
		creator = sw.Zenon.SelfAddress
	}
	if strings.TrimSpace(creator) == "" {
		return nil, nil, fmt.Errorf("this swap does not record the Zenon address that creates the "+
			"HTLC (%s side), so there is no chain to search. Paste the id in by hand instead",
			legOwner(sw.ZenonHtlcIsOurs()))
	}

	candidates, err := client.FindHtlcCreates(ctx, creator, sw.SecretHash,
		htlcSearchPages, htlcSearchPageSize)
	if err != nil {
		return nil, nil, fmt.Errorf("could not read %s's chain from the node: %w", creator, err)
	}
	if len(candidates) == 0 {
		return nil, nil, fmt.Errorf("nothing in the last %d transactions from %s creates an HTLC "+
			"locked to this swap's hash. Either it has not been created yet, it is not confirmed "+
			"yet -- a new one takes a couple of momentums -- or it was made from a different "+
			"address than the one this swap records",
			htlcSearchPages*htlcSearchPageSize, creator)
	}

	want := m.zenonExpectations(ctx, sw)
	var rejected []string
	for _, c := range candidates {
		info, gerr := client.GetHtlcByID(ctx, c.ID)
		if gerr != nil {
			// Gone from the contract: unlocked, reclaimed, or never confirmed.
			// It is not the entry to adopt, and saying so by id is what lets a
			// user tell "already settled" from "wrong hash".
			rejected = append(rejected, fmt.Sprintf("%s is no longer in the contract", c.ID))
			continue
		}
		w := want
		w.ExpectID = c.ID
		if verr := client.Verify(info, w); verr != nil {
			rejected = append(rejected, fmt.Sprintf("%s: %v", c.ID, verr))
			continue
		}
		// Found and checked. Going through VerifyZenon rather than recording it
		// here is deliberate: that is the one place that writes what an entry
		// says onto the swap, and having two would be two chances to disagree.
		return m.VerifyZenon(ctx, id, c.ID)
	}

	return nil, nil, fmt.Errorf("found %d HTLC%s locked to this swap's hash from %s, and none of "+
		"them matches the agreed terms -- %s",
		len(candidates), plural(len(candidates)), creator, strings.Join(rejected, "; "))
}

// plural is the "s" on a count, so a message can name one candidate or five
// without reading like a template.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// decimalToBaseUnits converts a human decimal amount ("1.25") into the token's
// integer base units, without going through a float.
func decimalToBaseUnits(s string, decimals int) (*big.Int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("amount is empty")
	}
	if strings.HasPrefix(s, "-") {
		return nil, errors.New("amount must not be negative")
	}
	if decimals < 0 || decimals > 30 {
		return nil, fmt.Errorf("token reports an implausible decimals value of %d", decimals)
	}

	intPart, frac, _ := strings.Cut(s, ".")
	if len(frac) > decimals {
		return nil, fmt.Errorf("amount has %d decimal places but the token has only %d",
			len(frac), decimals)
	}
	frac += strings.Repeat("0", decimals-len(frac))

	combined := intPart + frac
	if combined == "" {
		return nil, fmt.Errorf("%q is not a valid amount", s)
	}
	v, ok := new(big.Int).SetString(combined, 10)
	if !ok {
		return nil, fmt.Errorf("%q is not a valid decimal amount", s)
	}
	return v, nil
}
