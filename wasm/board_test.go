package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	btcecdsa "github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"

	"github.com/zenon/ferry-web/wasm/znn"
)

func testIdentity(t *testing.T) *BoardIdentity {
	t.Helper()
	id, err := NewBoardIdentity()
	if err != nil {
		t.Fatalf("NewBoardIdentity: %v", err)
	}
	return id
}

func samplePost(id string) BoardPost {
	now := time.Now()
	return BoardPost{
		Version:    1,
		ID:         id,
		Network:    "mainnet",
		Side:       LegSend,
		Role:       RoleInitiator,
		AmountSats: 1_000_000,
		ZenonAmt:   "1200",
		LockHours:  48,
		Status:     StatusOpen,
		Note:       "no rush",
		CreatedAt:  now.Unix(),
		ExpiresAt:  now.Add(DefaultPostTTL()).Unix(),
	}
}

func TestPostRoundTrips(t *testing.T) {
	id := testIdentity(t)
	post := samplePost("abcd1234")

	ev, err := SealPost(id, post)
	if err != nil {
		t.Fatalf("SealPost: %v", err)
	}
	if ev.Kind != boardKind {
		t.Fatalf("kind is %d, want %d", ev.Kind, boardKind)
	}
	// The four tags a reader's filter depends on. A post that reaches a relay
	// without them is a post nobody subscribed to the board will ever see, and
	// nothing else in this test would notice.
	for _, want := range [][2]string{
		{"d", post.ID},
		{"t", boardTag()},
		{"n", "mainnet"},
		{"s", StatusOpen},
	} {
		if got := tagValue(ev, want[0]); got != want[1] {
			t.Errorf("tag %q is %q, want %q", want[0], got, want[1])
		}
	}
	if tagValue(ev, "expiration") == "" {
		t.Error("no NIP-40 expiration tag, so relays cannot drop this post themselves")
	}

	listing, err := ReadPost(ev, "mainnet", time.Now())
	if err != nil {
		t.Fatalf("ReadPost refused a post this build just signed: %v", err)
	}
	if listing.Author != id.PubKey {
		t.Errorf("author is %q, want %q", listing.Author, id.PubKey)
	}
	if listing.Post.AmountSats != post.AmountSats || listing.Post.ZenonAmt != post.ZenonAmt {
		t.Errorf("terms changed in transit: %+v", listing.Post)
	}
	if len(listing.Problems) != 0 {
		t.Errorf("unexpected problems: %v", listing.Problems)
	}
	if listing.Expired {
		t.Error("a post with a day to run reads as expired")
	}
}

// The `n` tag carries the network, which is a setting a user can change --
// including on a development build. Point dev at "mainnet" for a moment and its
// test posts would land in the same public index as real offers on the very
// relays that carry both, unless the `t` tag itself differs. So the tag is
// scoped to the instance, the same way browser storage is, and this is the test
// that a dev build cannot be talked out of it by its own settings.
func TestBoardTagIsScopedToTheInstance(t *testing.T) {
	original := BuildEnv
	t.Cleanup(func() { BuildEnv = original })

	BuildEnv = EnvProd
	prodTag := boardTag()
	if prodTag != "ferry-board-v1" {
		t.Fatalf("prod board tag is %q", prodTag)
	}

	BuildEnv = EnvDev
	devTag := boardTag()
	if devTag == prodTag {
		t.Fatal("the dev build uses the same board tag as prod")
	}
	if !strings.Contains(devTag, "dev") {
		t.Fatalf("dev board tag %q does not say so", devTag)
	}

	// The tag actually reaches the wire, on both event kinds a board publishes —
	// a post and a take — because a reader finds either by subscribing on it.
	id := testIdentity(t)
	post := samplePost("abcd1234")
	post.Network = "mainnet" // exactly the misconfiguration this guards against
	ev, err := SealPost(id, post)
	if err != nil {
		t.Fatal(err)
	}
	if got := tagValue(ev, "t"); got != devTag {
		t.Errorf("a post published by the dev build carries tag %q, want %q", got, devTag)
	}

	other := testIdentity(t)
	code, err := NewSessionCode()
	if err != nil {
		t.Fatal(err)
	}
	take, err := SealTake(id, other.PubKey, Take{Version: 1, PostID: "abcd1234", Code: code})
	if err != nil {
		t.Fatal(err)
	}
	if got := tagValue(take, "t"); got != devTag {
		t.Errorf("a take sent by the dev build carries tag %q, want %q", got, devTag)
	}
}

// A test post is made to watch one thing happen and then abandoned, and only
// the browser that made it can withdraw it — so a day-long default leaves every
// experiment standing on public relays until tomorrow. The development instance
// gets fifteen minutes instead, and both defaults still have to sit inside the
// bounds a post is allowed to choose, or the module would refuse its own.
func TestDefaultPostTTLIsShorterOnTheDevInstance(t *testing.T) {
	original := BuildEnv
	t.Cleanup(func() { BuildEnv = original })

	BuildEnv = EnvProd
	prod := DefaultPostTTL()
	BuildEnv = EnvDev
	dev := DefaultPostTTL()

	if prod != 24*time.Hour {
		t.Errorf("prod default is %s, want 24h", prod)
	}
	if dev != 15*time.Minute {
		t.Errorf("dev default is %s, want 15m", dev)
	}
	if dev >= prod {
		t.Errorf("the dev default (%s) is not shorter than prod's (%s)", dev, prod)
	}
	for name, ttl := range map[string]time.Duration{"prod": prod, "dev": dev} {
		if ttl < MinPostTTL || ttl > MaxPostTTL {
			t.Errorf("the %s default (%s) is outside the %s..%s a post may choose",
				name, ttl, MinPostTTL, MaxPostTTL)
		}
	}
}

// The property the whole design rests on: a post is a document only its author
// can change. Editing one and handing it on has to fail, or "signed so nobody
// else can tamper with them" is decoration.
func TestPostRefusesTampering(t *testing.T) {
	id := testIdentity(t)
	ev, err := SealPost(id, samplePost("abcd1234"))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("edited terms", func(t *testing.T) {
		// A relay, or anyone between, rewriting the price. The id no longer
		// matches the content it is supposed to hash, which is caught before
		// the signature is even considered.
		bad := *ev
		var post BoardPost
		if err := json.Unmarshal([]byte(ev.Content), &post); err != nil {
			t.Fatal(err)
		}
		post.ZenonAmt = "1"
		raw, err := json.Marshal(post)
		if err != nil {
			t.Fatal(err)
		}
		bad.Content = string(raw)
		if _, err := ReadPost(&bad, "mainnet", time.Now()); err == nil {
			t.Fatal("an edited post was accepted")
		}
	})

	t.Run("edited terms with a recomputed id", func(t *testing.T) {
		// The thorough version: the attacker rewrites the content AND fixes the
		// id so it hashes correctly. Only the signature stands between that and
		// a forged offer.
		bad := *ev
		var post BoardPost
		if err := json.Unmarshal([]byte(ev.Content), &post); err != nil {
			t.Fatal(err)
		}
		post.ZenonAmt = "1"
		raw, err := json.Marshal(post)
		if err != nil {
			t.Fatal(err)
		}
		bad.Content = string(raw)
		fixed, err := bad.eventID()
		if err != nil {
			t.Fatal(err)
		}
		bad.ID = hex.EncodeToString(fixed[:])
		if _, err := ReadPost(&bad, "mainnet", time.Now()); err == nil {
			t.Fatal("a re-hashed edit was accepted without a valid signature")
		}
	})

	t.Run("re-signed under another key", func(t *testing.T) {
		// Not a forgery so much as impersonation: somebody republishing the same
		// terms under their own key. It has to READ fine — it is their post now
		// — and it must not carry the original author's name.
		other := testIdentity(t)
		var post BoardPost
		if err := json.Unmarshal([]byte(ev.Content), &post); err != nil {
			t.Fatal(err)
		}
		theirs, err := SealPost(other, post)
		if err != nil {
			t.Fatal(err)
		}
		listing, err := ReadPost(theirs, "mainnet", time.Now())
		if err != nil {
			t.Fatalf("a validly signed copy should read: %v", err)
		}
		if listing.Author == id.PubKey {
			t.Fatal("a post re-signed by somebody else is still attributed to the original author")
		}
	})

	t.Run("filed under a different slot", func(t *testing.T) {
		// The subtle one. A relay keys an addressable event by its `d` tag, so a
		// post whose body claims another id is one that could never be edited or
		// withdrawn — the author's replacement would land in a different slot.
		bad := samplePost("abcd1234")
		signed, err := SealPost(id, bad)
		if err != nil {
			t.Fatal(err)
		}
		signed.Tags[0] = []string{"d", "deadbeef"}
		// Re-signed so the failure is the mismatch and not the broken signature
		// that editing a tag would otherwise cause.
		priv, err := id.PrivKey()
		if err != nil {
			t.Fatal(err)
		}
		if err := signEvent(priv, signed); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPost(signed, "mainnet", time.Now()); err == nil {
			t.Fatal("a post filed under a slot it does not name was accepted")
		}
	})
}

// Two versions of one post sharing a `created_at` is a coin flip, not an edit.
//
// NIP-01 resolves a replaceable-event tie by keeping the LOWEST event id, so a
// withdrawal that ties with the edit it retracts loses roughly half the time —
// the offer stays live for everybody except its author, whose own store was
// written locally and shows it gone. Readers merging the pair disagreed with
// each other for the same reason. The fix is not to create the tie.
func TestARepublishIsAlwaysStrictlyNewerThanWhatItReplaces(t *testing.T) {
	id := testIdentity(t)
	post := samplePost("abcd1234")

	first, err := SealPost(id, post)
	if err != nil {
		t.Fatal(err)
	}

	// The collision case: a second publish inside the same second. Without a
	// floor both events carry the same timestamp and relays pick by id.
	second, err := SealPostAfter(id, post, first.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if second.CreatedAt <= first.CreatedAt {
		t.Fatalf("a republish is stamped %d against the %d it replaces, so relays would resolve "+
			"the two by event id rather than by which is newer", second.CreatedAt, first.CreatedAt)
	}

	// It still occupies the same slot — being newer must not make it a different
	// post, or a relay would keep both and the board would show two.
	if tagValue(first, "d") != tagValue(second, "d") {
		t.Fatal("the republish landed in a different slot, so it adds rather than replaces")
	}

	// And a republish that is genuinely later is left alone rather than pushed
	// further out. The floor is a floor, not an increment.
	later := time.Now().Add(time.Hour).Unix()
	third, err := SealPostAfter(id, post, 0)
	if err != nil {
		t.Fatal(err)
	}
	if third.CreatedAt > later {
		t.Fatal("an uncontested publish was stamped into the future")
	}
}

func TestPostExpiryIsJudgedByTheReader(t *testing.T) {
	id := testIdentity(t)
	post := samplePost("abcd1234")
	post.ExpiresAt = post.CreatedAt + int64(MinPostTTL/time.Second)

	ev, err := SealPost(id, post)
	if err != nil {
		t.Fatal(err)
	}
	// The whole point of carrying the deadline in the body as well as in the
	// tag: most relays do not implement NIP-40, so the reader's clock is what
	// actually retires a post.
	listing, err := ReadPost(ev, "mainnet", time.Unix(post.ExpiresAt+1, 0))
	if err != nil {
		t.Fatalf("an expired post should still READ, so it can be shown as expired: %v", err)
	}
	if !listing.Expired {
		t.Fatal("a post past its deadline did not read as expired")
	}
	if listing.Post.Live(time.Unix(post.ExpiresAt+1, 0)) {
		t.Fatal("an expired post is still Live")
	}
	if !listing.Post.Live(time.Unix(post.CreatedAt+1, 0)) {
		t.Fatal("a post inside its window is not Live")
	}
}

func TestPostValidationRefusesIncoherentTerms(t *testing.T) {
	id := testIdentity(t)
	for name, breakIt := range map[string]func(*BoardPost){
		"no amount":          func(p *BoardPost) { p.AmountSats = 0 },
		"negative amount":    func(p *BoardPost) { p.AmountSats = -1 },
		"no zenon amount":    func(p *BoardPost) { p.ZenonAmt = "  " },
		"negative zenon":     func(p *BoardPost) { p.ZenonAmt = "-5" },
		"unknown network":    func(p *BoardPost) { p.Network = "dogecoin" },
		"nonsense side":      func(p *BoardPost) { p.Side = Leg("sideways") },
		"nonsense role":      func(p *BoardPost) { p.Role = Role("bystander") },
		"nonsense status":    func(p *BoardPost) { p.Status = "haggling" },
		"inverted band":      func(p *BoardPost) { p.MinSats, p.MaxSats = 900, 100 },
		"amount below band":  func(p *BoardPost) { p.MinSats = p.AmountSats + 1 },
		"amount above band":  func(p *BoardPost) { p.MaxSats = p.AmountSats - 1 },
		"expires before set": func(p *BoardPost) { p.ExpiresAt = p.CreatedAt - 1 },
		"essay for a note":   func(p *BoardPost) { p.Note = strings.Repeat("x", 501) },
		"bad zenon address":  func(p *BoardPost) { p.ZnnAddr = "z1nonsense" },
		"bad zenon token":    func(p *BoardPost) { p.ZenonToken = "zts1nonsense" },
		"future version":     func(p *BoardPost) { p.Version = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			post := samplePost("abcd1234")
			breakIt(&post)
			if _, err := SealPost(id, post); err == nil {
				t.Fatal("this was published")
			}
		})
	}
}

// ---------- wallet proofs ----------

// signBitcoinMessage does what a wallet's signMessage(msg, "ecdsa") does, so the
// verifier is tested against the format it will actually meet rather than
// against itself.
func signBitcoinMessage(t *testing.T, priv *btcec.PrivateKey, message string) string {
	t.Helper()
	hash, err := magicHash(message)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := btcecdsa.SignCompact(priv, hash, true)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(sig)
}

func TestBTCProofAcceptsEveryAddressFormAWalletMightUse(t *testing.T) {
	id := testIdentity(t)
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	params, err := NetworkParams("mainnet")
	if err != nil {
		t.Fatal(err)
	}
	pkh := btcutil.Hash160(priv.PubKey().SerializeCompressed())

	legacy, err := btcutil.NewAddressPubKeyHash(pkh, params)
	if err != nil {
		t.Fatal(err)
	}
	segwit, err := btcutil.NewAddressWitnessPubKeyHash(pkh, params)
	if err != nil {
		t.Fatal(err)
	}
	redeem, err := txscript.PayToAddrScript(segwit)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := btcutil.NewAddressScriptHash(redeem, params)
	if err != nil {
		t.Fatal(err)
	}
	taproot, err := btcutil.NewAddressTaproot(
		schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(priv.PubKey())), params)
	if err != nil {
		t.Fatal(err)
	}

	// One key, four addresses, and a wallet that never says which one it signed
	// with. Refusing three of the four would refuse most wallets — UniSat
	// defaults to taproot.
	for name, addr := range map[string]string{
		"legacy":         legacy.EncodeAddress(),
		"native segwit":  segwit.EncodeAddress(),
		"wrapped segwit": wrapped.EncodeAddress(),
		"taproot":        taproot.EncodeAddress(),
	} {
		t.Run(name, func(t *testing.T) {
			proof := WalletProof{
				Scheme:  ProofBTC,
				Address: addr,
				Sig:     signBitcoinMessage(t, priv, BindStatement(id.PubKey, addr)),
			}
			if err := VerifyProof(proof, id.PubKey, "mainnet"); err != nil {
				t.Fatalf("a genuine proof was refused: %v", err)
			}
		})
	}
}

func TestBTCProofRefusesWhatItShould(t *testing.T) {
	id := testIdentity(t)
	other := testIdentity(t)
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	params, _ := NetworkParams("mainnet")
	mine, err := btcutil.NewAddressWitnessPubKeyHash(
		btcutil.Hash160(priv.PubKey().SerializeCompressed()), params)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := btcutil.NewAddressWitnessPubKeyHash(
		btcutil.Hash160(stranger.PubKey().SerializeCompressed()), params)
	if err != nil {
		t.Fatal(err)
	}
	addr := mine.EncodeAddress()
	good := signBitcoinMessage(t, priv, BindStatement(id.PubKey, addr))

	t.Run("claiming somebody else's address", func(t *testing.T) {
		// The attack the address comparison exists for: a real signature from a
		// real key, attached to an address that key does not hold.
		proof := WalletProof{Scheme: ProofBTC, Address: theirs.EncodeAddress(), Sig: good}
		if err := VerifyProof(proof, id.PubKey, "mainnet"); err == nil {
			t.Fatal("a proof for an address the signer does not hold was accepted")
		}
	})

	t.Run("lifted onto another board key", func(t *testing.T) {
		// Why the statement names the key as well as the address: without it,
		// this signature would bind the same address to anybody's key.
		proof := WalletProof{Scheme: ProofBTC, Address: addr, Sig: good}
		if err := VerifyProof(proof, other.PubKey, "mainnet"); err == nil {
			t.Fatal("a proof made for one board key verified against another")
		}
	})

	t.Run("not a signature at all", func(t *testing.T) {
		for _, sig := range []string{"", "not base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
			proof := WalletProof{Scheme: ProofBTC, Address: addr, Sig: sig}
			if err := VerifyProof(proof, id.PubKey, "mainnet"); err == nil {
				t.Fatalf("%q was accepted as a signature", sig)
			}
		}
	})

	t.Run("unknown scheme", func(t *testing.T) {
		proof := WalletProof{Scheme: "trust-me", Address: addr, Sig: good}
		if err := VerifyProof(proof, id.PubKey, "mainnet"); err == nil {
			t.Fatal("an unknown proof scheme was accepted")
		}
	})
}

// A signed message is a signature over a hash by a key — no chain appears in it
// anywhere, and only the ENCODING of the address differs between networks. So a
// proof made with a wallet on one network has to verify on a board set to
// another, and refusing them made the feature unusable exactly where it is most
// used: UniSat has no regtest chain at all, so a developer on the regtest
// instance can only ever sign with a mainnet address.
//
// Nothing is given away by accepting it — the statement still names the board
// key and the address, so the proof cannot be lifted onto either.
func TestBTCProofDoesNotCareWhichNetworkTheBoardIsOn(t *testing.T) {
	id := testIdentity(t)
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}

	for _, signedOn := range []string{"mainnet", "testnet", "signet", "regtest"} {
		params, err := NetworkParams(signedOn)
		if err != nil {
			t.Fatal(err)
		}
		wallet, err := btcutil.NewAddressWitnessPubKeyHash(
			btcutil.Hash160(priv.PubKey().SerializeCompressed()), params)
		if err != nil {
			t.Fatal(err)
		}
		addr := wallet.EncodeAddress()
		proof := WalletProof{
			Scheme:  ProofBTC,
			Address: addr,
			Sig:     signBitcoinMessage(t, priv, BindStatement(id.PubKey, addr)),
		}
		// Every board, including the ones this address is not written for.
		for _, boardOn := range []string{"mainnet", "testnet", "signet", "regtest"} {
			if err := VerifyProof(proof, id.PubKey, boardOn); err != nil {
				t.Errorf("a %s address was refused on a %s board: %v", signedOn, boardOn, err)
			}
		}
	}
}

// The Syrius path. Nothing produces one of these yet -- the extension has no way
// to sign a message -- so this test IS the specification: sign the statement's
// raw UTF-8 bytes with the account's ed25519 key, return the signature and the
// public key. If the extension does something else, this is the test that fails
// and verifyZNNProof is the function that changes.
func TestZNNProofIsReadyForTheExtension(t *testing.T) {
	id := testIdentity(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := znn.DeriveAddress(pub)
	if err != nil {
		t.Fatal(err)
	}
	statement := BindStatement(id.PubKey, addr)

	good := WalletProof{
		Scheme:  ProofZNN,
		Address: addr,
		PubKey:  hex.EncodeToString(pub),
		Sig:     hex.EncodeToString(ed25519.Sign(priv, []byte(statement))),
	}
	if err := VerifyProof(good, id.PubKey, "mainnet"); err != nil {
		t.Fatalf("a correctly formed Zenon proof was refused: %v", err)
	}

	t.Run("claiming an address the key does not hold", func(t *testing.T) {
		otherPub, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		otherAddr, err := znn.DeriveAddress(otherPub)
		if err != nil {
			t.Fatal(err)
		}
		bad := good
		bad.Address = otherAddr
		if err := VerifyProof(bad, id.PubKey, "mainnet"); err == nil {
			t.Fatal("a proof for somebody else's address was accepted")
		}
	})

	t.Run("signature over a different statement", func(t *testing.T) {
		bad := good
		bad.Sig = hex.EncodeToString(ed25519.Sign(priv, []byte("something else entirely")))
		if err := VerifyProof(bad, id.PubKey, "mainnet"); err == nil {
			t.Fatal("a signature over other text was accepted")
		}
	})

	t.Run("wrong sizes", func(t *testing.T) {
		short := good
		short.PubKey = hex.EncodeToString(pub[:31])
		if err := VerifyProof(short, id.PubKey, "mainnet"); err == nil {
			t.Fatal("a 31-byte public key was accepted")
		}
		stub := good
		stub.Sig = hex.EncodeToString([]byte("nope"))
		if err := VerifyProof(stub, id.PubKey, "mainnet"); err == nil {
			t.Fatal("a 4-byte signature was accepted")
		}
	})
}

// A proof is only a badge if it is for an address the post actually names.
// Otherwise it verifies something true about an address nobody is trading with,
// and the badge would read as if it applied to the one on screen.
func TestReadPostWillNotBadgeAnUnrelatedAddress(t *testing.T) {
	id := testIdentity(t)
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	params, _ := NetworkParams("mainnet")
	proven, err := btcutil.NewAddressWitnessPubKeyHash(
		btcutil.Hash160(priv.PubKey().SerializeCompressed()), params)
	if err != nil {
		t.Fatal(err)
	}
	addr := proven.EncodeAddress()

	post := samplePost("abcd1234")
	// The address in the post is not the address the proof is about.
	post.BtcAddr = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	post.Proofs = []WalletProof{{
		Scheme:  ProofBTC,
		Address: addr,
		Sig:     signBitcoinMessage(t, priv, BindStatement(id.PubKey, addr)),
	}}

	ev, err := SealPost(id, post)
	if err != nil {
		t.Fatal(err)
	}
	listing, err := ReadPost(ev, "mainnet", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Verified) != 0 {
		t.Fatalf("badged %v for an address the post does not name", listing.Verified)
	}
	if len(listing.Problems) == 0 {
		t.Fatal("no problem reported for a proof about an unrelated address")
	}
}

// ---------- takes ----------

func TestTakeReachesOnlyItsRecipient(t *testing.T) {
	maker := testIdentity(t)
	taker := testIdentity(t)
	eavesdropper := testIdentity(t)

	code, err := NewSessionCode()
	if err != nil {
		t.Fatal(err)
	}
	ev, err := SealTake(taker, maker.PubKey, Take{
		Version:    1,
		PostID:     "abcd1234",
		Code:       code,
		AmountSats: 500_000,
		Note:       "can do this now",
	})
	if err != nil {
		t.Fatalf("SealTake: %v", err)
	}

	// The code is the room, so the one thing that must never be true is that it
	// is readable off the wire.
	if strings.Contains(ev.Content, NormalizeSessionCode(code)) {
		t.Fatal("the session code is in the event content in the clear")
	}

	got, err := OpenTake(maker, ev)
	if err != nil {
		t.Fatalf("the maker could not open a take addressed to them: %v", err)
	}
	if NormalizeSessionCode(got.Take.Code) != NormalizeSessionCode(code) {
		t.Fatal("the code did not survive the round trip")
	}
	if got.From != taker.PubKey {
		t.Fatalf("take is from %q, want %q", got.From, taker.PubKey)
	}
	if got.Take.AmountSats != 500_000 {
		t.Fatalf("amount is %d, want 500000", got.Take.AmountSats)
	}

	// Everyone else, including the taker's own copy coming back off a relay.
	if _, err := OpenTake(eavesdropper, ev); err == nil {
		t.Fatal("a third party opened a take addressed to somebody else")
	}
	if _, err := OpenTake(taker, ev); err == nil {
		t.Fatal("the sender opened their own take, which means the `p` check is not holding")
	}
}

func TestTakeRefusesWhatItShould(t *testing.T) {
	maker := testIdentity(t)
	taker := testIdentity(t)
	code, err := NewSessionCode()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("half a code", func(t *testing.T) {
		// A short code derives a room a third party could stumble into, which is
		// exactly what sealing the take was for.
		if _, err := SealTake(taker, maker.PubKey, Take{
			Version: 1, PostID: "abcd1234", Code: "ABCD",
		}); err == nil {
			t.Fatal("a truncated session code was sealed into a take")
		}
	})

	t.Run("no post", func(t *testing.T) {
		if _, err := SealTake(taker, maker.PubKey, Take{
			Version: 1, Code: code,
		}); err == nil {
			t.Fatal("a take that names no post was accepted")
		}
	})

	t.Run("your own post", func(t *testing.T) {
		if _, err := SealTake(taker, taker.PubKey, Take{
			Version: 1, PostID: "abcd1234", Code: code,
		}); err == nil {
			t.Fatal("a take addressed to its own sender was accepted")
		}
	})

	t.Run("tampered content", func(t *testing.T) {
		ev, err := SealTake(taker, maker.PubKey, Take{
			Version: 1, PostID: "abcd1234", Code: code,
		})
		if err != nil {
			t.Fatal(err)
		}
		ev.Content = base64.StdEncoding.EncodeToString([]byte("not a sealed box"))
		if _, err := OpenTake(maker, ev); err == nil {
			t.Fatal("a rewritten take was opened")
		}
	})
}

func TestWithdrawalIsSomethingOnlyTheAuthorCanDo(t *testing.T) {
	author := testIdentity(t)
	del, err := SealDelete(author, "abcd1234")
	if err != nil {
		t.Fatalf("SealDelete: %v", err)
	}
	if del.Kind != deleteKind {
		t.Fatalf("kind is %d, want %d", del.Kind, deleteKind)
	}
	// A relay honours a deletion request only from the key that signed the
	// original, and the `a` coordinate is what names it. Getting that string
	// wrong is a silent no-op, so it is worth pinning.
	want := "30777:" + author.PubKey + ":abcd1234"
	if got := tagValue(del, "a"); got != want {
		t.Fatalf("delete coordinate is %q, want %q", got, want)
	}
	if err := verifyEvent(del); err != nil {
		t.Fatalf("the deletion request does not verify: %v", err)
	}
}

func TestIdentityBindingsHoldOnePerScheme(t *testing.T) {
	id := testIdentity(t)
	id.Bind(WalletProof{Scheme: ProofBTC, Address: "bc1first"})
	id.Bind(WalletProof{Scheme: ProofZNN, Address: "z1first"})
	id.Bind(WalletProof{Scheme: ProofBTC, Address: "bc1second"})

	if len(id.Bindings) != 2 {
		t.Fatalf("holding %d bindings, want 2", len(id.Bindings))
	}
	// "Which Bitcoin address is this person" has one answer, so re-binding
	// replaces rather than accumulates — two would leave a reader picking.
	if got := id.Binding(ProofBTC); got == nil || got.Address != "bc1second" {
		t.Fatalf("re-binding did not replace: %+v", got)
	}
	id.Unbind(ProofBTC)
	if id.Binding(ProofBTC) != nil {
		t.Fatal("unbinding left the proof in place")
	}
	if id.Binding(ProofZNN) == nil {
		t.Fatal("unbinding one scheme removed another")
	}
}

// A post or a take may only name an address this browser has proven, on every
// chain it settles on. The gate in the page is a product guarantee; this is the
// one that survives devtools.
func TestBoardRefusesAnAddressThatIsNotProven(t *testing.T) {
	// Real addresses: publishing validates the shape of each before it gets as
	// far as asking who proved it, so a placeholder would fail the wrong check.
	const btcAddr = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	znnAddr, err := znn.DeriveAddress(pub)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	otherZnn, err := znn.DeriveAddress(otherPub)
	if err != nil {
		t.Fatal(err)
	}

	// Fresh store per case: an identity's bindings are what is under test, and
	// sharing one would make each case depend on the last.
	setup := func(t *testing.T, bindings ...WalletProof) *API {
		t.Helper()
		api := &API{Store: NewStore(NewMemStorage())}
		id, err := api.Store.Identity()
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range bindings {
			id.Bind(b)
		}
		if err := api.Store.SaveIdentity(id); err != nil {
			t.Fatal(err)
		}
		return api
	}

	publish := func(t *testing.T, api *API, btc, znn string) error {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"side": LegSend, "role": RoleInitiator,
			"amountSats": 100_000, "zenonAmt": "1200",
			"btcAddr": btc, "znnAddr": znn,
			"settings": map[string]any{"network": "mainnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = handleBoardPublish(t.Context(), api, body)
		return err
	}

	proven := []WalletProof{
		{Scheme: ProofBTC, Address: btcAddr},
		{Scheme: ProofZNN, Address: znnAddr},
	}

	t.Run("nothing proven", func(t *testing.T) {
		err := publish(t, setup(t), btcAddr, znnAddr)
		if err == nil || !strings.Contains(err.Error(), "Bitcoin") {
			t.Fatalf("published with no proof at all: %v", err)
		}
	})

	// Half is not enough for a trade with two legs, and the refusal names the
	// half that is missing rather than asking again for the one already held.
	t.Run("only the Bitcoin half proven", func(t *testing.T) {
		err := publish(t, setup(t, proven[0]), btcAddr, znnAddr)
		if err == nil || !strings.Contains(err.Error(), "Zenon") {
			t.Fatalf("published with no Zenon proof: %v", err)
		}
		if strings.Contains(err.Error(), "Bitcoin") {
			t.Fatalf("the refusal asks for a proof already held: %v", err)
		}
	})

	// A proof for a different address of the same chain is not a proof of this
	// one — the exact case somebody who switched wallet accounts lands in.
	t.Run("proven, but for another address", func(t *testing.T) {
		api := setup(t, proven[0], WalletProof{Scheme: ProofZNN, Address: otherZnn})
		err := publish(t, api, btcAddr, znnAddr)
		if err == nil || !strings.Contains(err.Error(), otherZnn) {
			t.Fatalf("published against a proof for another address: %v", err)
		}
	})

	t.Run("both proven", func(t *testing.T) {
		if err := publish(t, setup(t, proven...), btcAddr, znnAddr); err != nil {
			t.Fatalf("a fully proven offer was refused: %v", err)
		}
	})

	// The same rule from the taker's end, where the addresses travel sealed
	// rather than in the open. Sealing is not proving.
	t.Run("taking", func(t *testing.T) {
		body := func(btc, znn string) []byte {
			raw, err := json.Marshal(map[string]any{
				"author":  strings.Repeat("ab", 32),
				"postId":  "p1",
				"btcAddr": btc, "znnAddr": znn,
			})
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		if _, err := handleBoardTake(t.Context(), setup(t), body(btcAddr, znnAddr)); err == nil {
			t.Fatal("a take carrying unproven addresses was sealed")
		}
		api := setup(t, proven...)
		if _, err := handleBoardTake(t.Context(), api, body(btcAddr, znnAddr)); err != nil {
			t.Fatalf("a fully proven take was refused: %v", err)
		}
	})
}

// A take is stamped by whoever signed it, and a relay delivers whatever a key
// will sign. A stamp the page cannot print is refused at the read boundary --
// before the box is opened -- so one such take cannot take the inbox down
// with it, and a stamp further ahead than a clock could be wrong is refused
// the same way. A post's own times are held to the same window.
func TestBoardTimesMustBePlausible(t *testing.T) {
	maker, taker := testIdentity(t), testIdentity(t)
	code, err := NewSessionCode()
	if err != nil {
		t.Fatal(err)
	}
	take := Take{Version: 1, PostID: "abcd1234", Code: code, AmountSats: 500_000}
	takerPriv, err := taker.PrivKey()
	if err != nil {
		t.Fatal(err)
	}
	stamped := func(at int64) *NostrEvent {
		t.Helper()
		ev, err := SealTake(taker, maker.PubKey, take)
		if err != nil {
			t.Fatalf("SealTake: %v", err)
		}
		// Re-stamp and re-sign: the stamp is the author's, and a valid
		// signature over an absurd one is exactly what a relay can deliver.
		ev.CreatedAt = at
		if err := signEvent(takerPriv, ev); err != nil {
			t.Fatalf("signEvent: %v", err)
		}
		return ev
	}
	if _, err := OpenTake(maker, stamped(time.Now().Unix())); err != nil {
		t.Fatalf("a take stamped now was refused: %v", err)
	}
	if _, err := OpenTake(maker, stamped(time.Now().Add(23*time.Hour).Unix())); err != nil {
		t.Errorf("a take stamped a day ahead (a wrong clock) was refused: %v", err)
	}
	for name, at := range map[string]int64{
		"beyond what a Date can hold": 1 << 50,
		"the far future":              time.Now().Add(400 * 24 * time.Hour).Unix(),
		"before the board existed":    1_000_000,
		"negative":                    -1,
		"two days ahead":              time.Now().Add(48 * time.Hour).Unix(),
	} {
		if _, err := OpenTake(maker, stamped(at)); err == nil {
			t.Errorf("%s: a take stamped %d was opened", name, at)
		}
	}

	// The window's edges, exactly: the floor and the ceiling are inside it,
	// one second beyond either is not, and a day ahead is the last instant
	// a take is read.
	if err := plausibleBoardTime(boardTimeFloor); err != nil {
		t.Errorf("the floor itself is refused: %v", err)
	}
	if err := plausibleBoardTime(boardTimeCeiling); err != nil {
		t.Errorf("the ceiling itself is refused: %v", err)
	}
	if err := plausibleBoardTime(boardTimeFloor - 1); err == nil {
		t.Error("one second before the floor is admitted")
	}
	if err := plausibleBoardTime(boardTimeCeiling + 1); err == nil {
		t.Error("one second after the ceiling is admitted")
	}
	edge := time.Now().Add(takeFuture).Unix()
	if _, err := OpenTake(maker, stamped(edge-5)); err != nil {
		t.Errorf("a take five seconds inside the future bound was refused: %v", err)
	}
	if _, err := OpenTake(maker, stamped(edge+5)); err == nil {
		t.Error("a take five seconds beyond the future bound was opened")
	}

	post := samplePost("abcd1234")
	post.CreatedAt, post.ExpiresAt = time.Now().Unix(), time.Now().Add(24*time.Hour).Unix()
	if err := post.validate(); err != nil {
		t.Errorf("a post with ordinary times was refused: %v", err)
	}
	huge := post
	huge.ExpiresAt = 1 << 50
	if err := huge.validate(); err == nil || !strings.Contains(err.Error(), "outside any time") {
		t.Errorf("a post expiring beyond any Date was accepted: %v", err)
	}
	old := post
	old.CreatedAt = 1_000_000
	if err := old.validate(); err == nil || !strings.Contains(err.Error(), "outside any time") {
		t.Errorf("a post created before the board existed was accepted: %v", err)
	}
}

// Inbound board events and posts are bounded before signature/JSON/ECDSA work
// so one stranger's bloated post cannot monopolise the WASM module lock.
func TestReadPostAndValidateEnforceBounds(t *testing.T) {
	// 1. ReadPost refuses oversized content and tag bloat BEFORE verifyEvent.
	if _, err := ReadPost(nil, "mainnet", time.Now()); err == nil {
		t.Fatal("ReadPost accepted nil event")
	}
	hugeContent := &NostrEvent{
		Kind:    boardKind,
		Content: strings.Repeat("a", maxPostContentBytes+1),
	}
	if _, err := ReadPost(hugeContent, "mainnet", time.Now()); err == nil || !strings.Contains(err.Error(), "payload") {
		t.Fatalf("ReadPost did not refuse oversized content before verifyEvent: %v", err)
	}
	manyTags := &NostrEvent{
		Kind:    boardKind,
		Content: "{}",
		Tags:    make([][]string, maxPostTags+1),
	}
	if _, err := ReadPost(manyTags, "mainnet", time.Now()); err == nil || !strings.Contains(err.Error(), "tags") {
		t.Fatalf("ReadPost did not refuse excessive tags: %v", err)
	}
	wideTag := &NostrEvent{
		Kind:    boardKind,
		Content: "{}",
		Tags:    [][]string{make([]string, maxPostTagElems+1)},
	}
	if _, err := ReadPost(wideTag, "mainnet", time.Now()); err == nil || !strings.Contains(err.Error(), "elements") {
		t.Fatalf("ReadPost did not refuse wide tag: %v", err)
	}
	bigTagVal := &NostrEvent{
		Kind:    boardKind,
		Content: "{}",
		Tags:    [][]string{{"d", strings.Repeat("x", maxPostTagBytes+1)}},
	}
	if _, err := ReadPost(bigTagVal, "mainnet", time.Now()); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("ReadPost did not refuse oversized tag bytes: %v", err)
	}

	// 2. BoardPost.validate caps proofs count, duplicate schemes, and field lengths.
	for name, breakIt := range map[string]func(*BoardPost){
		"too many proofs": func(p *BoardPost) {
			p.Proofs = []WalletProof{
				{Scheme: ProofBTC, Address: "bc1q", Sig: "aa"},
				{Scheme: ProofZNN, Address: "z1q", Sig: "bb"},
				{Scheme: "extra", Address: "x", Sig: "cc"},
			}
		},
		"duplicate proof scheme": func(p *BoardPost) {
			p.Proofs = []WalletProof{
				{Scheme: ProofBTC, Address: "bc1q", Sig: "aa"},
				{Scheme: ProofBTC, Address: "bc1q", Sig: "bb"},
			}
		},
		"empty proof scheme": func(p *BoardPost) {
			p.Proofs = []WalletProof{{Scheme: "", Address: "bc1q", Sig: "aa"}}
		},
		"overlong proof sig": func(p *BoardPost) {
			p.Proofs = []WalletProof{{Scheme: ProofBTC, Address: "bc1q", Sig: strings.Repeat("A", maxProofSigLen+1)}}
		},
		"overlong proof pubkey": func(p *BoardPost) {
			p.Proofs = []WalletProof{{Scheme: ProofZNN, Address: "z1q", PubKey: strings.Repeat("a", maxProofPubKeyLen+1)}}
		},
		"overlong proof address": func(p *BoardPost) {
			p.Proofs = []WalletProof{{Scheme: ProofBTC, Address: strings.Repeat("a", maxPostBtcAddrLen+1)}}
		},
		"overlong zenonAmt": func(p *BoardPost) {
			p.ZenonAmt = strings.Repeat("1", maxPostZenonAmtLen+1)
		},
		"overlong btcAddr": func(p *BoardPost) {
			p.BtcAddr = strings.Repeat("a", maxPostBtcAddrLen+1)
		},
		"lockHours above maxLockHours": func(p *BoardPost) {
			p.LockHours = maxLockHours + 1
		},
		"lockHours 720 refused": func(p *BoardPost) {
			p.LockHours = 720
		},
	} {
		t.Run(name, func(t *testing.T) {
			post := samplePost("abcd1234")
			breakIt(&post)
			if err := post.validate(); err == nil {
				t.Fatalf("validate() accepted %s", name)
			}
		})
	}

	// 3. Valid worst-case escaped notes (500 '&', '<', '\n') with both proofs
	//    round-trip cleanly through SealPost -> ReadPost, and lockHours=maxLockHours
	//    is accepted.
	id := testIdentity(t)
	for name, note := range map[string]string{
		"plain":   strings.Repeat("a", 500),
		"amp":     strings.Repeat("&", 500),
		"newline": strings.Repeat("\n", 500),
		"lt":      strings.Repeat("<", 500),
	} {
		t.Run("roundtrip/"+name, func(t *testing.T) {
			p := samplePost("abcd1234")
			p.LockHours = maxLockHours
			p.Note = note
			p.BtcAddr = "bcrt1p" + strings.Repeat("q", 58)
			p.ZnnAddr = "z1qq6eg8n43g032hanpsfp02qcdmv7zfj3y2lt5d"
			p.Proofs = []WalletProof{
				{Scheme: ProofBTC, Address: p.BtcAddr, Sig: strings.Repeat("A", 88)},
				{Scheme: ProofZNN, Address: p.ZnnAddr, PubKey: strings.Repeat("a", 64), Sig: strings.Repeat("a", 128)},
			}
			ev, err := SealPost(id, p)
			if err != nil {
				t.Fatalf("SealPost(%s): %v", name, err)
			}
			if _, err := ReadPost(ev, p.Network, time.Now()); err != nil {
				t.Fatalf("ReadPost(%s) refused post SealPost produced (%d bytes): %v", name, len(ev.Content), err)
			}
		})
	}

	// 4. ReadPresence and OpenTake enforce event bounds BEFORE verifyEvent so
	//    multi-megabyte payloads and bloated tag arrays are rejected immediately.
	hugePresence := &NostrEvent{
		Kind:    presenceKind,
		Tags:    [][]string{{"d", presenceSlot}, {"x", strings.Repeat("y", 4<<20)}},
		Content: strings.Repeat("z", maxPresenceContentBytes+1),
	}
	if _, err := ReadPresence(hugePresence, "mainnet", time.Now()); err == nil || !strings.Contains(err.Error(), "payload") {
		t.Fatalf("ReadPresence did not reject oversized payload before verifyEvent: %v", err)
	}
	hugePresenceTags := &NostrEvent{
		Kind:    presenceKind,
		Tags:    [][]string{{"d", presenceSlot}, {"x", strings.Repeat("y", maxPostTagBytes+1)}},
		Content: `{"v":1,"network":"mainnet"}`,
	}
	if _, err := ReadPresence(hugePresenceTags, "mainnet", time.Now()); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("ReadPresence did not reject oversized tags before verifyEvent: %v", err)
	}
	hugeTake := &NostrEvent{
		Kind:    takeKind,
		Tags:    [][]string{{"p", id.PubKey}},
		Content: strings.Repeat("A", maxTakeContentBytes+1),
	}
	if _, err := OpenTake(id, hugeTake); err == nil || !strings.Contains(err.Error(), "payload") {
		t.Fatalf("OpenTake did not reject oversized payload before verifyEvent: %v", err)
	}
	hugeTakeTags := &NostrEvent{
		Kind:    takeKind,
		Tags:    [][]string{{"p", id.PubKey}, {"x", strings.Repeat("y", maxPostTagBytes+1)}},
		Content: "short",
	}
	if _, err := OpenTake(id, hugeTakeTags); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("OpenTake did not reject oversized tags before verifyEvent: %v", err)
	}
	// Oversized ID, PubKey, or Sig are rejected in checkEventBounds before verifyEvent.
	for name, bad := range map[string]*NostrEvent{
		"oversized id":     {Kind: boardKind, ID: strings.Repeat("a", 65), Content: "{}"},
		"oversized pubkey": {Kind: presenceKind, PubKey: strings.Repeat("b", 65), Content: "{}"},
		"oversized sig":    {Kind: takeKind, Sig: strings.Repeat("c", 129), Content: "short"},
	} {
		if err := checkEventBounds(bad, "test", maxPostContentBytes); err == nil {
			t.Fatalf("checkEventBounds accepted %s", name)
		}
	}

	// 5. Legacy posts with LockHours in (166..720] can still be withdrawn
	//    (StatusVoid) or marked done (StatusDone), while new StatusOpen posts
	//    above maxLockHours remain refused.
	for _, status := range []string{StatusVoid, StatusDone} {
		for _, hrs := range []int{200, 720} {
			p := samplePost("abcd1234")
			p.Status = status
			p.LockHours = hrs
			ev, err := SealPost(id, p)
			if err != nil {
				t.Fatalf("SealPost(%s, lockHours=%d) refused legacy withdrawal: %v", status, hrs, err)
			}
			if _, err := ReadPost(ev, p.Network, time.Now()); err != nil {
				t.Fatalf("ReadPost(%s, lockHours=%d) refused legacy withdrawal: %v", status, hrs, err)
			}
		}
	}
}
