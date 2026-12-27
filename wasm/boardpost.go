package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"

	"github.com/zenon/ferry-web/wasm/znn"
)

// One offer, its wire form, and the two things anybody does with it: publish
// one, or read somebody else's.
//
// The asymmetry between those two is the whole file. Publishing is a matter of
// filling in fields and signing them. READING is where every check lives,
// because a post is a document written by a stranger and handed over by a relay
// that is also a stranger -- so ReadPost re-derives the event id, re-checks the
// signature, re-verifies the wallet proofs against the network the reader is on,
// and refuses anything it cannot make sense of. A post that arrives is a claim;
// a post that comes back out of ReadPost is a claim with a name attached.

// BoardPost is an offer as it appears on the board.
//
// Deliberately NOT an Offer (swap.go). An Offer pins the terms of a swap that
// already exists -- it carries a secret hash and a pubkey hash, neither of which
// exists before somebody has created a swap -- and it is checked field by field
// against a create. A board post is the advertisement BEFORE that: it names what
// somebody wants to trade and nothing about how. Reusing Offer here would have
// meant inventing a secret hash for a swap nobody has agreed to, and then having
// CheckCreate compare against it.
//
// The two meet later, and through the existing path: a taker sends a session
// code, both sides join that session, and the maker's real swapoffer1 travels
// over it and lands in the create form through the same decoder a pasted one
// does. Nothing on the board becomes a swap term without passing that check.
type BoardPost struct {
	Version int `json:"v"`
	// ID is the `d` tag: the addressable slot this post occupies under its
	// author's key. Editing a post means republishing under the same ID, so this
	// is the identity of the OFFER rather than of one version of it.
	ID string `json:"id"`
	// Network the trade would happen on. A board is per network -- a mainnet
	// offer on a signet board is not a cheap offer, it is a mistake waiting.
	Network string `json:"network"`

	// Side is what the AUTHOR does with Bitcoin, in the same vocabulary a swap
	// uses: LegSend means they pay BTC and receive ZNN, LegReceive the reverse.
	// A taker takes Opposite(). Stated as the author's side rather than as
	// "buy"/"sell" because "buying" names no asset without a convention, and the
	// two sides of this trade are both currencies.
	Side Leg `json:"side"`
	// Role the author intends to take. Whoever initiates invents the secret and
	// gets the longer timelock, so it is a term, not a preference.
	Role Role `json:"role"`

	// AmountSats is the Bitcoin side, exactly. Min/Max, when set, say the author
	// will do any size in that band -- so a taker names an amount and the two
	// settle on one before a swap exists. Empty Min/Max means the amount is the
	// amount.
	AmountSats int64 `json:"amountSats"`
	MinSats    int64 `json:"minSats,omitempty"`
	MaxSats    int64 `json:"maxSats,omitempty"`

	// ZenonAmt is the decimal amount as typed, matching Offer.ZenonAmt and
	// CreateParams.ZenonAmount. Kept as text for the reason normalDecimal exists:
	// a number that has been through a float is a number that has changed.
	ZenonAmt   string `json:"zenonAmt"`
	ZenonToken string `json:"zenonToken,omitempty"`

	// LockHours the author proposes for their own Bitcoin contract. Advisory:
	// what actually protects the swap is auditLegOrdering against the real
	// contract, not a number in an advertisement.
	LockHours int `json:"lockHours,omitempty"`

	// Addresses the author is willing to advertise. Both optional, and neither is
	// needed to trade -- the addresses that matter are exchanged inside the swap.
	// They are here because a bound wallet proof has to name one, and because a
	// counterparty who can see where the money will come from can look it up.
	BtcAddr string `json:"btcAddr,omitempty"`
	ZnnAddr string `json:"znnAddr,omitempty"`

	// Proofs bind the addresses above to the key that signed this post. Absent
	// is normal and is shown as "unverified" rather than hidden.
	Proofs []WalletProof `json:"proofs,omitempty"`

	Status    string `json:"status"`
	Note      string `json:"note,omitempty"`
	CreatedAt int64  `json:"createdAt"`
	// ExpiresAt is duplicated into the NIP-40 `expiration` tag. Both, because
	// they do different jobs: the tag asks relays to drop the event, and this
	// field lets a reader whose relay ignored the tag drop it anyway. The
	// second is the one that is load-bearing -- expiration support is optional
	// and most relays do not have it.
	ExpiresAt int64 `json:"expiresAt"`

	// Completed is the author's own count of swaps they have finished. It is
	// self-reported, unverifiable, and trivially inflated, and it is carried
	// because people will ask for it -- shown labelled as the claim it is,
	// never as a score. Nothing in this app reads it.
	Completed int `json:"completed,omitempty"`
}

// forWire returns the copy that gets published: local bookkeeping cleared.
//
// VerifiedAt is when THIS browser checked a proof, which says nothing to anybody
// else -- a reader re-verifies rather than believing a timestamp a stranger
// wrote. Publishing it would be publishing a field that means nothing and could
// be read as if it meant something.
func (p BoardPost) forWire() BoardPost {
	out := p
	out.Proofs = make([]WalletProof, len(p.Proofs))
	for i, proof := range p.Proofs {
		proof.VerifiedAt = time.Time{}
		out.Proofs[i] = proof
	}
	if len(out.Proofs) == 0 {
		out.Proofs = nil
	}
	return out
}

// Expired reports whether this post is past its own deadline.
func (p BoardPost) Expired(now time.Time) bool {
	return p.ExpiresAt > 0 && now.Unix() >= p.ExpiresAt
}

// Live reports whether a post should appear on the open board: still standing,
// and not past its deadline.
func (p BoardPost) Live(now time.Time) bool {
	return p.Status == StatusOpen && !p.Expired(now)
}

// Standing reports whether this post is still out there being acted on -- open
// to takers, or taken and mid-trade -- as opposed to retracted, finished, or
// past its deadline.
//
// Wider than Live by exactly one status, and the difference is the point.
// StatusTaken is not on the open board, so it is not Live; but the offer is
// still on every relay, its author is still in a session about it, and takes
// addressed to it still arrive. Anything asking "is there still something out
// there depending on this record" -- which is what DeleteMyPost asks -- has to
// count it.
func (p BoardPost) Standing(now time.Time) bool {
	return (p.Status == StatusOpen || p.Status == StatusTaken) && !p.Expired(now)
}

// NewPostID returns a fresh addressable slot.
func NewPostID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Bounds enforced on inbound board events and post fields so one stranger's
// malformed or bloated relay event cannot tie up the WASM module and its global
// Web Lock in JSON unmarshalling or repeated ECDSA/taproot key recovery.
const (
	maxPostContentBytes     = 8192
	maxPresenceContentBytes = 256
	maxTakeContentBytes     = 8192
	maxPostTags             = 32
	maxPostTagElems         = 8
	maxPostTagBytes         = 2048
	maxPostProofs           = 2
	maxPostZenonAmtLen      = 40
	maxPostBtcAddrLen       = 128
	maxPostZnnAddrLen       = 64
	maxPostTokenLen         = 64
	maxProofSchemeLen       = 32
	maxProofPubKeyLen       = 130
	maxProofSigLen          = 256
)

// checkEventBounds refuses oversized Nostr event payloads and tag arrays
// BEFORE verifyEvent runs SHA-256 / JSON serialisation / Schnorr verification
// under the shared WASM lock.
func checkEventBounds(ev *NostrEvent, kindName string, maxContent int) error {
	if ev == nil {
		return fmt.Errorf("missing %s event", kindName)
	}
	if len(ev.ID) > 64 {
		return fmt.Errorf("%s event id is %d characters and the limit is 64", kindName, len(ev.ID))
	}
	if len(ev.PubKey) > 64 {
		return fmt.Errorf("%s event pubkey is %d characters and the limit is 64", kindName, len(ev.PubKey))
	}
	if len(ev.Sig) > 128 {
		return fmt.Errorf("%s event signature is %d characters and the limit is 128", kindName, len(ev.Sig))
	}
	if len(ev.Content) > maxContent {
		return fmt.Errorf("%s payload is %d bytes and the limit is %d",
			kindName, len(ev.Content), maxContent)
	}
	if len(ev.Tags) > maxPostTags {
		return fmt.Errorf("%s event has %d tags and the limit is %d",
			kindName, len(ev.Tags), maxPostTags)
	}
	tagBytes := 0
	for _, tag := range ev.Tags {
		if len(tag) > maxPostTagElems {
			return fmt.Errorf("%s tag has %d elements and the limit is %d",
				kindName, len(tag), maxPostTagElems)
		}
		for _, elem := range tag {
			tagBytes += len(elem)
			if tagBytes > maxPostTagBytes {
				return fmt.Errorf("%s tags exceed %d bytes", kindName, maxPostTagBytes)
			}
		}
	}
	return nil
}

// validate refuses a post that could not describe a trade.
//
// Run on the way OUT as well as on the way in, and that is deliberate: a post
// this app would refuse to read is a post it has no business publishing, and
// having one function decide both is what keeps the two from drifting apart. A
// stranger's post fails the same checks the author's did.
//
// It is about coherence, not about whether the price is sensible. Nothing here
// is in a position to know what a fair rate is, and a board that quietly hid
// offers it thought were bad would be a board with an opinion.
func (p BoardPost) validate() error {
	if p.Version != 1 {
		return fmt.Errorf("this is a version %d board post and this build reads version 1", p.Version)
	}
	if len(p.ID) == 0 || len(p.ID) > 64 {
		return errors.New("a board post needs an id of 1..64 characters")
	}
	for _, r := range p.ID {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return errors.New("a board post id is hex")
		}
	}
	if _, err := NetworkParams(p.Network); err != nil {
		return err
	}
	if p.Side != LegSend && p.Side != LegReceive {
		return fmt.Errorf("%q is not a side: it is %q or %q", p.Side, LegSend, LegReceive)
	}
	if p.Role != RoleInitiator && p.Role != RoleParticipant {
		return fmt.Errorf("%q is not a role: it is %q or %q", p.Role, RoleInitiator, RoleParticipant)
	}
	if !knownStatus(p.Status) {
		return fmt.Errorf("%q is not a board post status", p.Status)
	}
	if p.AmountSats <= 0 {
		return errors.New("a board post needs a Bitcoin amount above zero")
	}
	// A band that does not contain its own headline amount is a post whose two
	// halves disagree, and a taker would have no way to tell which one is meant.
	if p.MinSats < 0 || p.MaxSats < 0 {
		return errors.New("a size band cannot be negative")
	}
	if p.MinSats > 0 && p.MaxSats > 0 && p.MinSats > p.MaxSats {
		return fmt.Errorf("the smallest size (%d sat) is larger than the largest (%d sat)",
			p.MinSats, p.MaxSats)
	}
	if p.MinSats > 0 && p.AmountSats < p.MinSats {
		return fmt.Errorf("the amount (%d sat) is below this post's own minimum (%d sat)",
			p.AmountSats, p.MinSats)
	}
	if p.MaxSats > 0 && p.AmountSats > p.MaxSats {
		return fmt.Errorf("the amount (%d sat) is above this post's own maximum (%d sat)",
			p.AmountSats, p.MaxSats)
	}
	if strings.TrimSpace(p.ZenonAmt) == "" {
		return errors.New("a board post needs a Zenon amount — it is half the trade")
	}
	if len(p.ZenonAmt) > maxPostZenonAmtLen {
		return fmt.Errorf("that Zenon amount is %d characters and the limit is %d",
			len(p.ZenonAmt), maxPostZenonAmtLen)
	}
	if normalDecimal(p.ZenonAmt) == "" || strings.ContainsAny(p.ZenonAmt, "-eE") {
		return fmt.Errorf("%q is not a Zenon amount this can read", p.ZenonAmt)
	}
	if len(p.ZenonToken) > maxPostTokenLen {
		return fmt.Errorf("that Zenon token is %d characters and the limit is %d",
			len(p.ZenonToken), maxPostTokenLen)
	}
	if p.ZenonToken != "" {
		if _, err := znn.ParseTokenStandard(p.ZenonToken); err != nil {
			return err
		}
	}
	if len(p.BtcAddr) > maxPostBtcAddrLen {
		return fmt.Errorf("that Bitcoin address is %d characters and the limit is %d",
			len(p.BtcAddr), maxPostBtcAddrLen)
	}
	if len(p.ZnnAddr) > maxPostZnnAddrLen {
		return fmt.Errorf("that Zenon address is %d characters and the limit is %d",
			len(p.ZnnAddr), maxPostZnnAddrLen)
	}
	if p.ZnnAddr != "" {
		if _, err := znn.ParseAddress(p.ZnnAddr); err != nil {
			return err
		}
	}
	if len(p.Proofs) > maxPostProofs {
		return fmt.Errorf("a board post carries %d proofs and the limit is %d",
			len(p.Proofs), maxPostProofs)
	}
	seenSchemes := make(map[string]bool, len(p.Proofs))
	for _, pr := range p.Proofs {
		if pr.Scheme == "" || len(pr.Scheme) > maxProofSchemeLen {
			return fmt.Errorf("a proof scheme must be 1..%d characters", maxProofSchemeLen)
		}
		if seenSchemes[pr.Scheme] {
			return fmt.Errorf("a board post carries more than one %q proof", pr.Scheme)
		}
		seenSchemes[pr.Scheme] = true
		if len(pr.Address) > maxPostBtcAddrLen {
			return fmt.Errorf("a proof address is %d characters and the limit is %d",
				len(pr.Address), maxPostBtcAddrLen)
		}
		if len(pr.PubKey) > maxProofPubKeyLen {
			return fmt.Errorf("a proof public key is %d characters and the limit is %d",
				len(pr.PubKey), maxProofPubKeyLen)
		}
		if len(pr.Sig) > maxProofSigLen {
			return fmt.Errorf("a proof signature is %d characters and the limit is %d",
				len(pr.Sig), maxProofSigLen)
		}
	}
	// Open posts must fit within maxLockHours so counterparties' AuditContract
	// will accept the advertised lock. Void/done replacements allow up to the
	// historical 720h ceiling so pre-upgrade posts with longer locks can still
	// be withdrawn cleanly.
	maxLock := maxLockHours
	if p.Status == StatusVoid || p.Status == StatusDone {
		maxLock = 720
	}
	if p.LockHours < 0 || p.LockHours > maxLock {
		return fmt.Errorf("a lock of more than %d hours exceeds what counterparties will accept", maxLock)
	}
	// Bounded so one post cannot be used to push a megabyte through every relay
	// on the list. Generous enough for a real note and nothing like enough for
	// an essay.
	if len(p.Note) > 500 {
		return fmt.Errorf("that note is %d characters and the limit is 500", len(p.Note))
	}
	if p.CreatedAt <= 0 || p.ExpiresAt <= 0 {
		return errors.New("a board post needs a created and an expiry time")
	}
	if err := plausibleBoardTime(p.CreatedAt); err != nil {
		return fmt.Errorf("that post's creation time %w", err)
	}
	if err := plausibleBoardTime(p.ExpiresAt); err != nil {
		return fmt.Errorf("that post's expiry %w", err)
	}
	if p.ExpiresAt <= p.CreatedAt {
		return errors.New("that post expires before it was written")
	}
	if p.Completed < 0 {
		return errors.New("a completed count cannot be negative")
	}
	return nil
}

// A time on the board is a Unix timestamp chosen by whoever signed the
// event, and a relay this browser was pointed at can deliver anything a key
// will sign. Every one of them is read by a page that formats it, and a
// JavaScript Date is only defined for about 273,000 years around 1970: a
// value Go's int64 holds happily throws when the page tries to print it, and
// a throw in a shared render takes every neighbouring row down with it. So a
// time is admitted only inside a window nothing real falls outside of.
const (
	// boardTimeFloor is 2020-01-01T00:00:00Z. Nothing on this board predates
	// the software.
	boardTimeFloor = 1577836800
	// boardTimeCeiling is 2100-01-01T00:00:00Z. A post may expire a year out;
	// nothing needs a century, and this is far inside what a Date can hold.
	boardTimeCeiling = 4102444800
	// takeFuture is how far ahead of this reader's clock a take may be
	// stamped and still be read: a clock a day wrong, not a stamp from 2099.
	takeFuture = 24 * time.Hour
)

// plausibleBoardTime says whether t is a time this board could contain. The
// error reads as a continuation of "that ...".
func plausibleBoardTime(t int64) error {
	if t < boardTimeFloor || t > boardTimeCeiling {
		return fmt.Errorf("is %d, outside any time this board could hold", t)
	}
	return nil
}

// ---------- events ----------

// signEvent fills in the id and signature. The id is COMPUTED, never taken from
// the caller: it is what the signature commits to, so accepting one would make
// the signature a commitment to whatever somebody claimed.
func signEvent(priv *btcec.PrivateKey, ev *NostrEvent) error {
	ev.PubKey = hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey()))
	id, err := ev.eventID()
	if err != nil {
		return err
	}
	sig, err := schnorr.Sign(priv, id[:])
	if err != nil {
		return fmt.Errorf("sign board event: %w", err)
	}
	ev.ID = hex.EncodeToString(id[:])
	ev.Sig = hex.EncodeToString(sig.Serialize())
	return nil
}

// verifyEvent checks an event against the key it claims to be from.
//
// The difference from OpenSession is which key is authoritative. A session knows
// the key before it reads the event -- the code derives it -- so an event under
// any other key is an intruder. A board post arrives from somebody the reader
// has never heard of, so the event's own pubkey is the only candidate, and what
// is being established is not "this is who I expected" but "whoever this is,
// they wrote it and nobody edited it".
//
// That is enough for the property the board needs. It does not matter who the
// author is; it matters that only the author can edit or withdraw the post, and
// that is exactly what a signature over a recomputed id gives.
func verifyEvent(ev *NostrEvent) error {
	if ev == nil {
		return errors.New("no event")
	}
	want, err := ev.eventID()
	if err != nil {
		return err
	}
	// Recomputed rather than believed, for the reason OpenSession gives: the id
	// is what the signature is over, so taking the relay's copy of it would make
	// the signature check a check on nothing.
	if !strings.EqualFold(ev.ID, hex.EncodeToString(want[:])) {
		return errors.New("that event's id does not match its own contents, so it has been " +
			"altered since it was signed")
	}
	pubRaw, err := hex.DecodeString(ev.PubKey)
	if err != nil {
		return fmt.Errorf("that event's public key is not hex: %w", err)
	}
	pub, err := schnorr.ParsePubKey(pubRaw)
	if err != nil {
		return fmt.Errorf("that event's public key is not usable: %w", err)
	}
	sigRaw, err := hex.DecodeString(ev.Sig)
	if err != nil {
		return fmt.Errorf("that event's signature is not hex: %w", err)
	}
	sig, err := schnorr.ParseSignature(sigRaw)
	if err != nil {
		return fmt.Errorf("that event's signature is malformed: %w", err)
	}
	if !sig.Verify(want[:], pub) {
		return errors.New("that event's signature does not verify, so it was not written by " +
			"the key it names")
	}
	return nil
}

// tag returns the first value of the named tag, or "".
func tagValue(ev *NostrEvent, name string) string {
	for _, t := range ev.Tags {
		if len(t) >= 2 && t[0] == name {
			return t[1]
		}
	}
	return ""
}

// SealPost renders a post as the signed event to publish.
//
// The tags are not decoration. `d` is what makes the event addressable, and
// therefore what makes an edit an edit; `t` is the only thing a reader needs to
// know to find the board; `n` lets a relay filter a network out before it sends
// it; `s` lets one ask for open posts only. All four are single-letter, because
// those are the tags relays index.
func SealPost(identity *BoardIdentity, post BoardPost) (*NostrEvent, error) {
	return SealPostAfter(identity, post, 0)
}

// SealPostAfter is SealPost with a floor under the event's timestamp: the
// version this replaces, so the new one is guaranteed to be strictly newer.
//
// Without it, two versions of one post can share a `created_at`, and a second is
// not a hard window to hit -- edit and immediately withdraw, or renew a post
// twice. NIP-01 resolves a replaceable-event tie by keeping the event with the
// LOWEST id, which is a coin flip over a hash: roughly half the time a relay
// answers a withdrawal by keeping the offer and discarding the retraction. The
// author sees their own board update (their store was written locally) while
// everybody else keeps being offered a trade that was taken back.
//
// Ties also make readers disagree with each other, since two clients merging the
// same pair from relays that answered in different orders had no rule that
// picked the same winner -- see `accept` in useBoard.ts, which now mirrors
// NIP-01 for the same reason. But that is the smaller half: a tie broken
// consistently is still a withdrawal that may lose. Not creating the tie is what
// actually fixes it, and it costs one second on the rare republish that would
// have collided.
func SealPostAfter(identity *BoardIdentity, post BoardPost, notBefore int64) (*NostrEvent, error) {
	if err := post.validate(); err != nil {
		return nil, err
	}
	priv, err := identity.PrivKey()
	if err != nil {
		return nil, err
	}
	content, err := json.Marshal(post.forWire())
	if err != nil {
		return nil, err
	}
	if len(content) > maxPostContentBytes {
		return nil, fmt.Errorf("encoded board post is %d bytes and the limit is %d",
			len(content), maxPostContentBytes)
	}
	createdAt := time.Now().Unix()
	if createdAt <= notBefore {
		createdAt = notBefore + 1
	}
	ev := &NostrEvent{
		CreatedAt: createdAt,
		Kind:      boardKind,
		Tags: [][]string{
			{"d", post.ID},
			{"t", boardTag()},
			{"n", post.Network},
			{"s", post.Status},
			{"expiration", fmt.Sprint(post.ExpiresAt)},
		},
		Content: string(content),
	}
	if err := signEvent(priv, ev); err != nil {
		return nil, err
	}
	return ev, nil
}

// SealDelete builds the NIP-09 request to forget a post.
//
// Sent alongside the void replacement rather than instead of it, because a
// deletion request is a request: a relay may honour it, ignore it, or have
// never implemented it. The replacement is what actually works everywhere, and
// this is what tidies up on the relays that do more.
func SealDelete(identity *BoardIdentity, postID string) (*NostrEvent, error) {
	priv, err := identity.PrivKey()
	if err != nil {
		return nil, err
	}
	ev := &NostrEvent{
		CreatedAt: time.Now().Unix(),
		Kind:      deleteKind,
		Tags: [][]string{
			// The addressable coordinate, which is how NIP-09 names a
			// replaceable event: kind:pubkey:d.
			{"a", fmt.Sprintf("%d:%s:%s", boardKind, identity.PubKey, postID)},
			{"k", fmt.Sprint(boardKind)},
		},
		Content: "withdrawn by its author",
	}
	if err := signEvent(priv, ev); err != nil {
		return nil, err
	}
	return ev, nil
}

// Listing is a post as a reader gets it: the post, who wrote it, and what
// survived checking.
type Listing struct {
	Post BoardPost `json:"post"`
	// Author is the x-only key that signed it. The only durable identity on the
	// board, and what a taker seals a session code to.
	Author string `json:"author"`
	// EventID and PublishedAt are the relay's copy of when this version appeared.
	// Useful for showing "edited 4 minutes ago" and for nothing else -- an author
	// writes their own clock and can write any value into it.
	EventID     string `json:"eventId"`
	PublishedAt int64  `json:"publishedAt"`
	// Verified names the schemes whose proofs actually checked out, here, against
	// this reader's network. A proof that failed is not listed and its failure is
	// in Problems -- a badge that appears because a field was present would be
	// worse than no badge.
	Verified []string `json:"verified,omitempty"`
	// Problems are the things wrong with a post that did not make it unreadable:
	// a proof that failed, an address that does not parse. Shown, because a post
	// carrying a broken proof of somebody else's address is the single most
	// interesting thing that can appear on a board.
	Problems []string `json:"problems,omitempty"`
	// Mine is set by the caller side, not by this file: whether the author key is
	// this browser's own.
	Mine bool `json:"mine"`
	// Expired is computed at read time against the reader's clock, so a relay
	// that ignores NIP-40 cannot keep a dead post on the board.
	Expired bool `json:"expired"`
}

// ReadPost verifies one event off a relay and returns what it says.
//
// The order matters. Signature first, because an unsigned document has no author
// and there is nothing to attribute anything to. Then shape, so a post that
// cannot describe a trade is refused rather than displayed with blanks. Then the
// proofs, which are the only part that can fail WITHOUT the post being refused:
// a bad proof means an unverified post, not an invalid one, and hiding it would
// hide the evidence that somebody is claiming an address they do not hold.
func ReadPost(ev *NostrEvent, network string, now time.Time) (*Listing, error) {
	if err := checkEventBounds(ev, "board post", maxPostContentBytes); err != nil {
		return nil, err
	}
	if err := verifyEvent(ev); err != nil {
		return nil, err
	}
	if ev.Kind != boardKind {
		return nil, fmt.Errorf("event kind %d is not a ferry board post", ev.Kind)
	}
	var post BoardPost
	if err := json.Unmarshal([]byte(ev.Content), &post); err != nil {
		return nil, fmt.Errorf("that post is not readable: %w", err)
	}
	if err := post.validate(); err != nil {
		return nil, err
	}
	// The `d` tag is what a relay keys the post by, so a post whose body claims a
	// different id is one that would be edited by republishing under an id the
	// relay does not use -- a post nobody, including its author, could withdraw.
	if d := tagValue(ev, "d"); d != post.ID {
		return nil, fmt.Errorf("that post is filed under %q but calls itself %q", d, post.ID)
	}
	// Not a mismatch worth refusing over -- the body is what is signed and the
	// body wins -- but a reader filtering by network at the relay would never
	// have seen it, so the two disagreeing is worth saying out loud.
	listing := &Listing{
		Post:        post,
		Author:      ev.PubKey,
		EventID:     ev.ID,
		PublishedAt: ev.CreatedAt,
		Expired:     post.Expired(now),
	}
	if n := tagValue(ev, "n"); n != "" && n != post.Network {
		listing.Problems = append(listing.Problems,
			fmt.Sprintf("this post is tagged for %s but its terms say %s", n, post.Network))
	}
	if post.Network != network {
		listing.Problems = append(listing.Problems,
			fmt.Sprintf("this post is for %s and you are on %s", post.Network, network))
	}

	for _, proof := range post.Proofs {
		if err := VerifyProof(proof, ev.PubKey, post.Network); err != nil {
			listing.Problems = append(listing.Problems,
				fmt.Sprintf("its %s proof does not hold: %v", proof.Scheme, err))
			continue
		}
		// A proof for an address the post does not otherwise mention proves
		// something true about an address nobody is trading with. Refused as a
		// badge, because the badge would read as "this post's address is
		// verified".
		claimed := proof.Address
		switch proof.Scheme {
		case ProofBTC:
			if strings.TrimSpace(post.BtcAddr) != claimed {
				listing.Problems = append(listing.Problems,
					"its Bitcoin proof is for an address the post does not name")
				continue
			}
		case ProofZNN:
			if strings.TrimSpace(post.ZnnAddr) != claimed {
				listing.Problems = append(listing.Problems,
					"its Zenon proof is for an address the post does not name")
				continue
			}
		}
		listing.Verified = append(listing.Verified, proof.Scheme)
	}
	return listing, nil
}

// ---------- presence ----------

// Presence is a beat: one key, alive at one moment, signed.
//
// The content is a version and a network and nothing else, and the emptiness is
// the point -- the payload of a beat is its `created_at` and its signature.
// Anything more would be an author describing their own liveness, which is the
// one thing a reader must not take from them.
type Presence struct {
	Version int `json:"v"`
	// Network scopes a beat the way it scopes a post. A board is per network,
	// and presence answers a question asked about a row on one of them.
	Network string `json:"network"`
}

// SealPresence signs one beat.
//
// No amount of state travels with it, so this needs nothing from the store: an
// identity and a clock are the whole input. It is called on a timer, which is
// the other reason it stays this cheap.
func SealPresence(identity *BoardIdentity, network string) (*NostrEvent, error) {
	if _, err := NetworkParams(network); err != nil {
		return nil, err
	}
	priv, err := identity.PrivKey()
	if err != nil {
		return nil, err
	}
	content, err := json.Marshal(Presence{Version: 1, Network: network})
	if err != nil {
		return nil, err
	}
	now := time.Now()
	ev := &NostrEvent{
		CreatedAt: now.Unix(),
		Kind:      presenceKind,
		Tags: [][]string{
			// One slot per key: a beat replaces the last one rather than piling
			// up beside it. See presenceSlot.
			{"d", presenceSlot},
			{"t", boardTag()},
			{"n", network},
			{"expiration", fmt.Sprint(now.Add(PresenceTTL).Unix())},
		},
		Content: string(content),
	}
	if err := signEvent(priv, ev); err != nil {
		return nil, err
	}
	return ev, nil
}

// Seen is a verified beat: whose it was, and when they were last at a keyboard.
//
// Deliberately NOT a boolean. Whether a key is online is a function of the
// reader's clock and changes every second without anything arriving, so a
// boolean decided here would be a fact that silently rots -- the same reason
// Listing.Expired is recomputed rather than trusted, and the same reason the
// page re-judges it on a timer. What Go settles is the half that cannot be
// recomputed: that this beat is genuine, is for this network, and is not stamped
// in the future.
type Seen struct {
	// Author is the x-only key that signed the beat.
	Author string `json:"author"`
	// SeenAt is the author's own clock, checked against the reader's for skew
	// but not otherwise adjusted. Seconds, like every other Nostr timestamp.
	SeenAt int64 `json:"seenAt"`
	// StaleAfter is how many seconds a beat means "online" for, so the page
	// applies the same window this file does rather than a second copy of the
	// number. See PresenceStale.
	StaleAfter int64 `json:"staleAfter"`
}

// ReadPresence verifies one beat off a relay.
//
// Everything ReadPost checks and one thing it does not: how the timestamp sits
// against the reader's clock. A post's `created_at` decides only which of two
// versions of the same post wins, and both were signed by the same key -- so a
// forward-dated one can suppress nothing but its author's own earlier work. A
// BEAT's timestamp is the entire claim, and a key stamped an hour ahead would
// read as online for an hour. See PresenceSkew for why that is refused rather
// than clamped.
func ReadPresence(ev *NostrEvent, network string, now time.Time) (*Seen, error) {
	if err := checkEventBounds(ev, "presence beat", maxPresenceContentBytes); err != nil {
		return nil, err
	}
	if err := verifyEvent(ev); err != nil {
		return nil, err
	}
	if ev.Kind != presenceKind {
		return nil, fmt.Errorf("event kind %d is not a ferry presence beat", ev.Kind)
	}
	if d := tagValue(ev, "d"); d != presenceSlot {
		return nil, fmt.Errorf("that beat is filed under %q rather than %q", d, presenceSlot)
	}
	var p Presence
	if err := json.Unmarshal([]byte(ev.Content), &p); err != nil {
		return nil, fmt.Errorf("that beat is not readable: %w", err)
	}
	if p.Version != 1 {
		return nil, fmt.Errorf("this is a version %d presence beat and this build reads version 1",
			p.Version)
	}
	// Dropped rather than shown as a problem the way a post's network mismatch
	// is. A beat has nothing to display beside it -- it is one bit against
	// somebody else's row -- so the only thing to do with one from another board
	// is not to let it answer for this one.
	if p.Network != network {
		return nil, fmt.Errorf("that beat is for %s and you are on %s", p.Network, network)
	}
	if ev.CreatedAt > now.Add(PresenceSkew).Unix() {
		return nil, errors.New("that beat is stamped in the future, so it cannot say when its " +
			"author was last here")
	}
	// Ahead of this clock but within tolerance: an ordinary machine that has not
	// synced, not a claim worth refusing. Taken as "now" rather than at face
	// value, because a beat stamped a minute ahead would otherwise sit inside
	// the staleness window a minute longer than any beat should — quietly adding
	// the skew to PresenceStale for that author alone. The window has to mean
	// the same thing for everybody or it means nothing.
	seenAt := ev.CreatedAt
	if seenAt > now.Unix() {
		seenAt = now.Unix()
	}
	return &Seen{
		Author:     ev.PubKey,
		SeenAt:     seenAt,
		StaleAfter: int64(PresenceStale.Seconds()),
	}, nil
}

// ---------- takes ----------

// Take is a reader saying "this one, and here is where to meet".
//
// The session code is the whole payload and the reason this is sealed. A code is
// the room: session.go derives the publishing identity and the encryption key
// from it, so anyone holding one can read that conversation and post into it.
// Publishing a code on a public board would hand every reader the room.
//
// So the board advertises a KEY, and a taker mints a fresh code and seals it to
// that key. Every taker gets a room of their own, the author picks one, and a
// code is never in public. It also gives the author something a public code
// could not: several takes to choose between, which is what a board is for.
type Take struct {
	Version int `json:"v"`
	// PostID is the `d` of the post being taken, so an author with several posts
	// knows which one this is about.
	PostID string `json:"postId"`
	// Code is a session code the TAKER minted. Minted by the taker rather than
	// the author because the author may be asleep: a take has to be actionable
	// the moment it is read.
	Code string `json:"code"`
	// AmountSats is what the taker wants to do, within the post's band. Absent
	// means the post's headline amount.
	AmountSats int64 `json:"amountSats,omitempty"`

	// BtcAddr and ZnnAddr are where the TAKER wants each half of the trade paid.
	//
	// They travel here because this is the first moment the author could
	// possibly learn them, and because a take is the only leg of the
	// introduction that is private: a post is a notice in a square and carries
	// its author's addresses in the clear, but a taker is answering one
	// stranger, and sealing means only that stranger reads where their money
	// goes. Publishing a take in the open would put both.
	//
	// Of the two, the Zenon address is the one a swap cannot be built without —
	// an HTLC is created TO an address, so the author needs the taker's before
	// they can make their leg. The Bitcoin address is the taker's own payout and
	// the author never spends to it; it is carried so each side can see the
	// whole shape of what they are agreeing to, and so neither has to paste an
	// address into a chat window to be asked for it later.
	//
	// Optional in the wire format, required by the code that sends one — see
	// handleBoardTake. A take that predates this carries neither, and refusing
	// to READ those would hide requests the author can still answer.
	BtcAddr string `json:"btcAddr,omitempty"`
	ZnnAddr string `json:"znnAddr,omitempty"`

	// Note is free text. Shown as text, never parsed.
	Note string `json:"note,omitempty"`
	// SentAt is the taker's clock, for ordering an inbox.
	SentAt int64 `json:"sentAt,omitempty"`
}

func (t Take) validate() error {
	if t.Version != 1 {
		return fmt.Errorf("this is a version %d take and this build reads version 1", t.Version)
	}
	if t.PostID == "" || len(t.PostID) > 64 {
		return errors.New("a take has to name the post it is taking")
	}
	// Normalised and length-checked here rather than at join time, so a take
	// carrying half a code is refused at the door instead of opening a room
	// nobody is in.
	if len(t.Code) > 128 || len(NormalizeSessionCode(t.Code)) < 16 {
		return errors.New("that take carries no usable session code")
	}
	if t.AmountSats < 0 {
		return errors.New("a take cannot ask for a negative amount")
	}
	// Checked when present rather than required, so a take from a build that
	// predates carrying addresses still reads. An address that is present and
	// unparseable is a different thing entirely: it would reach the author as a
	// destination they might try to pay.
	if t.ZnnAddr != "" {
		if _, err := znn.ParseAddress(t.ZnnAddr); err != nil {
			return err
		}
	}
	if len(t.BtcAddr) > 128 || len(t.ZnnAddr) > 128 {
		return errors.New("that take carries an address far longer than any chain writes")
	}
	if len(t.Note) > 500 {
		return fmt.Errorf("that note is %d characters and the limit is 500", len(t.Note))
	}
	return nil
}

// boardShared derives the secret two board keys share.
//
// ECDH on secp256k1, with the x coordinate hashed under a label. The y parity of
// the peer's key is not known -- Nostr keys are x-only -- and does not need to
// be: negating a point leaves its x coordinate alone, so both sides land on the
// same value whichever parity the stored key had. NIP-04 rests on the same fact.
func boardShared(priv *btcec.PrivateKey, peerXOnly string) ([32]byte, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(peerXOnly))
	if err != nil {
		return [32]byte{}, fmt.Errorf("that board key is not hex: %w", err)
	}
	pub, err := schnorr.ParsePubKey(raw)
	if err != nil {
		return [32]byte{}, fmt.Errorf("that board key is not a usable public key: %w", err)
	}
	var point, product btcec.JacobianPoint
	pub.AsJacobian(&point)
	btcec.ScalarMultNonConst(&priv.Key, &point, &product)
	product.ToAffine()
	x := product.X.Bytes()
	return sha256.Sum256(append([]byte(boardECDHLabel+":"), x[:]...)), nil
}

// SealTake encrypts a take to the post's author and signs it under the taker's
// board key.
//
// Signed as well as encrypted, and the signature is the useful half for the
// author: it says which key sent this, which is the same key whose posts and
// history they can look up. An anonymous take would be a session code from
// nobody.
func SealTake(identity *BoardIdentity, authorPubKey string, take Take) (*NostrEvent, error) {
	if take.SentAt == 0 {
		take.SentAt = time.Now().Unix()
	}
	take.Code = NormalizeSessionCode(take.Code)
	if err := take.validate(); err != nil {
		return nil, err
	}
	priv, err := identity.PrivKey()
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(strings.TrimSpace(authorPubKey), identity.PubKey) {
		return nil, errors.New("that is your own post — taking it would open a room with yourself")
	}
	secret, err := boardShared(priv, authorPubKey)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(take)
	if err != nil {
		return nil, err
	}
	content, err := sealBox(secret, plain)
	if err != nil {
		return nil, err
	}
	if len(content) > maxTakeContentBytes {
		return nil, fmt.Errorf("encoded board take is %d bytes and the limit is %d",
			len(content), maxTakeContentBytes)
	}
	ev := &NostrEvent{
		CreatedAt: time.Now().Unix(),
		Kind:      takeKind,
		Tags: [][]string{
			// `p` is how Nostr addresses an event at somebody: it is what the
			// author subscribes on, and the only reason this reaches them.
			{"p", strings.TrimSpace(authorPubKey)},
			{"t", boardTag()},
			// Not `d` -- this kind is not addressable, and a `d` here would read
			// as replaceability it does not have. `e`-adjacent naming would be
			// wrong too: this references a post, not an event id.
			{"a", fmt.Sprintf("%d:%s:%s", boardKind, strings.TrimSpace(authorPubKey), take.PostID)},
		},
		Content: content,
	}
	if err := signEvent(priv, ev); err != nil {
		return nil, err
	}
	return ev, nil
}

// InboundTake is a take, opened, with the key that sent it.
type InboundTake struct {
	Take Take `json:"take"`
	// From is the taker's board key. The author's only handle on them, and what
	// makes "this is the same person who posted that offer last week" answerable.
	From    string `json:"from"`
	EventID string `json:"eventId"`
	At      int64  `json:"at"`
}

// OpenTake decrypts a take addressed to this identity.
//
// The signature is checked before the decryption is attempted, so a garbage
// event fails as a bad signature rather than as an undecryptable one -- which
// are different problems and would send somebody looking in different places.
func OpenTake(identity *BoardIdentity, ev *NostrEvent) (*InboundTake, error) {
	if err := checkEventBounds(ev, "board take", maxTakeContentBytes); err != nil {
		return nil, err
	}
	if err := verifyEvent(ev); err != nil {
		return nil, err
	}
	if ev.Kind != takeKind {
		return nil, fmt.Errorf("event kind %d is not a ferry board take", ev.Kind)
	}
	if p := tagValue(ev, "p"); !strings.EqualFold(p, identity.PubKey) {
		return nil, errors.New("that take is addressed to somebody else")
	}
	// Judged before the box is opened: a stamp the page cannot print is a
	// take the inbox cannot show, and one such take must not take the inbox
	// down with it. The signature already proves the author chose the stamp.
	if err := plausibleBoardTime(ev.CreatedAt); err != nil {
		return nil, fmt.Errorf("that take's timestamp %w", err)
	}
	if ev.CreatedAt > time.Now().Add(takeFuture).Unix() {
		return nil, fmt.Errorf("that take is stamped %s in the future, further than a clock "+
			"could be wrong", (time.Duration(ev.CreatedAt-time.Now().Unix()) * time.Second).Truncate(time.Hour))
	}
	priv, err := identity.PrivKey()
	if err != nil {
		return nil, err
	}
	secret, err := boardShared(priv, ev.PubKey)
	if err != nil {
		return nil, err
	}
	plain, err := openBox(secret, ev.Content)
	if err != nil {
		return nil, err
	}
	var take Take
	if err := json.Unmarshal(plain, &take); err != nil {
		return nil, fmt.Errorf("that take is not readable: %w", err)
	}
	if err := take.validate(); err != nil {
		return nil, err
	}
	return &InboundTake{Take: take, From: ev.PubKey, EventID: ev.ID, At: ev.CreatedAt}, nil
}
