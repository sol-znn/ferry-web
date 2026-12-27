package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/txscript"
	"github.com/zenon/ferry-web/wasm/znn"
)

// The token an HTLC holds is as much a term of the trade as how much of it, and
// nothing else in Verify constrains it: a counterparty can issue a token this
// morning and lock the agreed NUMBER of units of it, satisfying the hashlock,
// both parties, the expiry and the amount.
func TestZenonVerifyRefusesTheWrongToken(t *testing.T) {
	c := &znn.Client{}
	base := func() *znn.HtlcInfo {
		return &znn.HtlcInfo{
			HashLocked: "z1me", TimeLocked: "z1them",
			HashType: znn.HashTypeSHA256, KeyMaxSize: 32,
			Amount:        "1000000000",
			TokenStandard: znn.ZnnTokenStandard,
		}
	}
	want := znn.VerifyParams{
		ExpectRecipient: "z1me", ExpectSender: "z1them",
		ExpectTokenStandard: znn.ZnnTokenStandard,
		MinAmount:           big.NewInt(1_000_000_000),
	}
	if err := c.Verify(base(), want); err != nil {
		t.Fatalf("rejected an HTLC holding the agreed token: %v", err)
	}

	scam := base()
	scam.TokenStandard = "zts1scamxxxxxxxxxxxxxxxxxxx"
	err := c.Verify(scam, want)
	if err == nil {
		t.Fatal("accepted an HTLC holding a token nobody agreed to")
	}
	if !strings.Contains(err.Error(), "zts1scam") {
		t.Errorf("the rejection does not name the token that was found: %v", err)
	}
}

// A swap record written before the token field was defaulted still has to
// verify, and the creation form has always said a blank token means ZNN. If
// AgreedToken did not resolve that, such a record would produce an empty
// expectation -- which is the no-token-check hole all over again -- or an
// unfixable refusal, since the token is not editable after creation.
func TestAgreedTokenDefaultsToZnn(t *testing.T) {
	if got := (ZenonLeg{}).AgreedToken(); got != znn.ZnnTokenStandard {
		t.Errorf("a blank token standard resolves to %q, want %q", got, znn.ZnnTokenStandard)
	}
	const other = "zts1qsrxxxxxxxxxxxxxmrhjll"
	if got := (ZenonLeg{TokenStandard: other}).AgreedToken(); got != other {
		t.Errorf("a named token standard resolves to %q, want %q", got, other)
	}
	// And the expectation handed to Verify carries it, so a record with no
	// token still constrains which token the HTLC may hold.
	sw := &Swap{Leg: LegSend, Role: RoleInitiator}
	if got := zenonVerifyParams(sw).ExpectTokenStandard; got != znn.ZnnTokenStandard {
		t.Errorf("verification expects token %q, want %q", got, znn.ZnnTokenStandard)
	}
}

// An amount that was agreed and then not compared must not come back as one
// that matched. This is the fail-open the token-decimals lookup used to have:
// any error there left MinAmount nil, Verify returned nil, and the card printed
// "amount ... all match".
func TestZenonVerifyRefusesAnUncheckableAmount(t *testing.T) {
	c := &znn.Client{}
	info := &znn.HtlcInfo{
		HashLocked: "z1me", TimeLocked: "z1them",
		HashType: znn.HashTypeSHA256, KeyMaxSize: 32, Amount: "1000000000",
	}
	err := c.Verify(info, znn.VerifyParams{
		ExpectRecipient:   "z1me",
		AmountUncheckable: "could not read token zts1... from the node",
	})
	if err == nil {
		t.Fatal("reported a skipped amount check as a passed one")
	}
	if !strings.Contains(err.Error(), "could not be checked") {
		t.Errorf("the rejection does not say the check was skipped: %v", err)
	}
}

// Nothing an entry says may become one of the swap's own terms. Adopting the
// observed token as the agreed one is what would let a rejected HTLC pass on a
// second attempt: the first verification records the counterparty's token as
// "what we agreed", and the second finds them equal.
func TestVerificationNeverAdoptsTheObservedToken(t *testing.T) {
	const scam = "zts1scamxxxxxxxxxxxxxxxxxxx"
	for name, sw := range map[string]*Swap{
		"a swap that named a token":    {Zenon: ZenonLeg{TokenStandard: znn.ZnnTokenStandard}},
		"a swap that named none":       {},
		"a swap with an amount agreed": {Zenon: ZenonLeg{AmountDisplay: "10"}},
	} {
		// The write-back VerifyZenon performs, without the node round trip.
		sw.Zenon.HtlcID = "aa" + strings.Repeat("00", 31)
		sw.Zenon.ObservedToken = scam
		sw.Zenon.Verified = false

		if sw.Zenon.TokenStandard == scam {
			t.Errorf("%s: the observed token became the agreed one", name)
		}
		if got := zenonVerifyParams(sw).ExpectTokenStandard; got == scam {
			t.Errorf("%s: a re-verification would now expect the counterparty's token", name)
		}
	}
}

// The node is asked for one entry. An answer describing a different one is not
// the object being verified, whatever it says.
func TestZenonVerifyRefusesAnotherEntry(t *testing.T) {
	c := &znn.Client{}
	info := &znn.HtlcInfo{
		ID: "aa" + strings.Repeat("00", 31), HashLocked: "z1me",
		HashType: znn.HashTypeSHA256, KeyMaxSize: 32, Amount: "1",
	}
	if err := c.Verify(info, znn.VerifyParams{ExpectID: info.ID}); err != nil {
		t.Fatalf("rejected the entry that was asked for: %v", err)
	}
	if err := c.Verify(info, znn.VerifyParams{ExpectID: "bb" + strings.Repeat("00", 31)}); err == nil {
		t.Error("accepted an answer describing a different entry")
	}
}

// A 64-character hex string is also valid base64, decoding without complaint
// into 48 meaningless bytes -- so "try base64, fall back to hex on error" never
// reached the fallback and a hex hashlock failed verification against a
// 96-character value.
func TestHashLockAcceptsBothEncodings(t *testing.T) {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i)
	}
	wantHex := hex.EncodeToString(raw)

	for name, encoded := range map[string]string{
		"base64 (what a go-zenon node sends)": base64.StdEncoding.EncodeToString(raw),
		"hex (what some tooling sends)":       wantHex,
	} {
		info := &znn.HtlcInfo{HashLock: encoded}
		if got := info.HashLockHex(); got != wantHex {
			t.Errorf("%s: HashLockHex = %s, want %s", name, got, wantHex)
		}
	}
}

// A locktime the parser reads as a sensible number but CHECKLOCKTIMEVERIFY
// refuses to read at all is a contract that passes every check this program
// makes and has a refund branch no node will ever execute. The parser is the
// last point before funding at which that can be caught.
func TestParseRejectsLocktimesTheScriptEngineWillNot(t *testing.T) {
	refund, redeem := mustKey(t), mustKey(t)
	_, hash, _ := NewSecret()
	locktime := time.Now().Add(48 * time.Hour).Unix()

	good := buildTemplate(t, SecretSize, hash, redeem.PKH, locktime, refund.PKH)
	if _, err := ParseContract(good); err != nil {
		t.Fatalf("rejected a well-formed contract: %v", err)
	}

	// The same value, padded to eight bytes. Bitcoin's CLTV reads at most five.
	padded := make([]byte, 8)
	for i, v := 0, locktime; i < 8; i, v = i+1, v>>8 {
		padded[i] = byte(v)
	}
	if _, err := ParseContract(templateWithRawLocktime(t, hash, redeem.PKH, padded, refund.PKH)); err == nil {
		t.Error("accepted a locktime wider than CHECKLOCKTIMEVERIFY will read")
	}

	// Five bytes is legal for CLTV, but only when the fifth is not pure padding.
	nonMinimal := make([]byte, 5)
	for i, v := 0, locktime; i < 5; i, v = i+1, v>>8 {
		nonMinimal[i] = byte(v)
	}
	if nonMinimal[4] != 0 {
		t.Fatalf("test needs a locktime that fits in four bytes, got a fifth byte of %#x", nonMinimal[4])
	}
	if _, err := ParseContract(templateWithRawLocktime(t, hash, redeem.PKH, nonMinimal, refund.PKH)); err == nil {
		t.Error("accepted a non-minimally-encoded locktime, which MINIMALDATA rejects")
	}
}

// templateWithRawLocktime emits the contract shape with the locktime pushed as
// exactly the given bytes, which ScriptBuilder.AddInt64 will not do.
func templateWithRawLocktime(t *testing.T, hash, pkhRedeem, locktime, pkhRefund []byte) []byte {
	t.Helper()
	b := txscript.NewScriptBuilder()
	b.AddOp(txscript.OP_IF)
	b.AddOp(txscript.OP_SIZE)
	b.AddInt64(SecretSize)
	b.AddOp(txscript.OP_EQUALVERIFY)
	b.AddOp(txscript.OP_SHA256)
	b.AddData(hash)
	b.AddOp(txscript.OP_EQUALVERIFY)
	b.AddOp(txscript.OP_DUP)
	b.AddOp(txscript.OP_HASH160)
	b.AddData(pkhRedeem)
	b.AddOp(txscript.OP_ELSE)
	b.AddData(locktime)
	b.AddOp(txscript.OP_CHECKLOCKTIMEVERIFY)
	b.AddOp(txscript.OP_DROP)
	b.AddOp(txscript.OP_DUP)
	b.AddOp(txscript.OP_HASH160)
	b.AddData(pkhRefund)
	b.AddOp(txscript.OP_ENDIF)
	b.AddOp(txscript.OP_EQUALVERIFY)
	b.AddOp(txscript.OP_CHECKSIG)
	script, err := b.Script()
	if err != nil {
		t.Fatalf("build template: %v", err)
	}
	return script
}

// A node that cannot answer is not a chain that disagrees.
//
// The two used to be recorded identically -- VerifyPending cleared, Verified
// false -- and everything downstream reads that as an answer: useAutoRefresh
// stops re-reading the leg, `owed` in the UI never releases the HTLC id over a
// session because it waits on `verified`, and autopilot will not fund the
// participant's Bitcoin leg. So one unreadable token lookup, on an HTLC that
// was entirely correct, silently ended the swap's ability to move on its own
// and left somebody to notice and press Send by hand.
func TestAnUnansweredCheckLeavesTheLegPending(t *testing.T) {
	const (
		id     = "aa" + "00000000000000000000000000000000000000000000000000000000000000"
		mine   = "z1me"
		theirs = "z1them"
	)
	secretHash := bytes.Repeat([]byte{0xab}, 32)

	// A node that knows the entry, and answers everything else asked of it
	// except the one call `tokenOK` switches off.
	node := func(tokenOK bool, hashLock []byte) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			reply := func(result any) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID, "result": result,
				})
			}
			switch req.Method {
			case "ledger.getFrontierMomentum":
				reply(map[string]any{"height": 30000, "timestamp": time.Now().Unix()})
			case "embedded.htlc.getById":
				reply(map[string]any{
					"id": id, "timeLocked": mine, "hashLocked": theirs,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": time.Now().Add(48 * time.Hour).Unix(),
					"hashType":       znn.HashTypeSHA256, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hashLock),
				})
			case "embedded.token.getByZts":
				if !tokenOK {
					http.Error(w, "node is having a bad minute", http.StatusServiceUnavailable)
					return
				}
				reply(map[string]any{
					"name": "Zenon", "symbol": "ZNN",
					"tokenStandard": znn.ZnnTokenStandard, "decimals": 8,
				})
			default:
				http.Error(w, "unexpected method "+req.Method, http.StatusNotFound)
			}
		}))
	}

	// LegReceive is this user's own Zenon HTLC -- the one whose id has to reach
	// the counterparty, which is where the stall was felt.
	verify := func(t *testing.T, srv *httptest.Server) *Swap {
		t.Helper()
		m := &Manager{Store: NewStore(NewMemStorage()), Znn: znn.New(srv.URL), Network: "regtest"}
		sw := &Swap{
			ID: "abcdef0123456789", Network: "regtest",
			Role: RoleInitiator, Leg: LegReceive, SecretHash: secretHash,
			Zenon: ZenonLeg{
				HtlcID: id, SelfAddress: mine, PeerAddress: theirs,
				TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			},
		}
		if err := m.Store.Save(sw); err != nil {
			t.Fatalf("could not save the swap: %v", err)
		}
		got, _, err := m.VerifyZenon(t.Context(), sw.ID, id)
		if err == nil {
			t.Fatal("accepted an HTLC it could not fully check")
		}
		if got == nil {
			t.Fatal("no swap came back from a refusal that read the entry")
		}
		return got
	}

	t.Run("a check that could not run keeps asking", func(t *testing.T) {
		srv := node(false, secretHash)
		defer srv.Close()
		got := verify(t, srv)
		if got.Zenon.Verified {
			t.Error("an unchecked amount was reported as verified")
		}
		if !got.Zenon.VerifyPending {
			t.Error("a node that could not answer was recorded as a verdict: the leg will " +
				"never be re-read, and its id will never reach the counterparty")
		}
	})

	t.Run("a disagreement is an answer", func(t *testing.T) {
		srv := node(true, bytes.Repeat([]byte{0xcd}, 32))
		defer srv.Close()
		got := verify(t, srv)
		if got.Zenon.VerifyPending {
			t.Error("an HTLC read and found wanting was left pending, which reads as " +
				"'not checked yet' and hides a real mismatch behind a spinner")
		}
		if got.Zenon.VerifyError == "" {
			t.Error("a refusal recorded no reason")
		}
	})
}

// A term the swap never recorded is not a check switched off; it is a check
// that cannot run, and a check that cannot run must not read as one that
// passed. This is the finding: an HTLC paying the counterparty's own address
// verified clean on a swap created without an address of its own, and the
// unlock that followed published the preimage for it.
func TestVerifyRefusesTermsThatWereNeverAgreed(t *testing.T) {
	c := &znn.Client{}
	info := &znn.HtlcInfo{
		HashLocked: "z1attacker", TimeLocked: "z1them",
		HashType: znn.HashTypeSHA256, KeyMaxSize: 32,
		Amount: "1000000000", TokenStandard: znn.ZnnTokenStandard,
	}
	err := c.Verify(info, znn.VerifyParams{
		ExpectTokenStandard: znn.ZnnTokenStandard,
		MissingTerms:        []string{"this swap records no Zenon address of your own"},
	})
	if err == nil {
		t.Fatal("an HTLC verified with no recipient to check it against")
	}
	if !strings.Contains(err.Error(), "no Zenon address of your own") {
		t.Errorf("the refusal does not name the missing term: %v", err)
	}
	if znn.CheckIncomplete(err) {
		t.Error("a term nobody agreed was recorded as a check to ask the node about again")
	}
}

// zenonStubNode is a Zenon node that knows one HTLC entry, described by
// `entry` each time it is asked, and one token with the given decimals.
func zenonStubNode(t *testing.T, entry func() map[string]any, decimals int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "ledger.getFrontierMomentum":
			reply(map[string]any{"height": 30000, "timestamp": time.Now().Unix()})
		case "embedded.htlc.getById":
			reply(entry())
		case "embedded.token.getByZts":
			reply(map[string]any{"name": "Zenon", "symbol": "ZNN",
				"tokenStandard": znn.ZnnTokenStandard, "decimals": decimals})
		default:
			http.Error(w, "unexpected method "+req.Method, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const (
	f03Mine     = "z1qq6eg8n43g032hanpsfp02qcdmv7zfj3y2lt5d"
	f03Attacker = "z1qqvwzz2xq7q5gwk6uhcddgrpxlfcyzc8rsu82s"
	f03HtlcID   = "9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f9f"
)

// An entry that matches every term but the payee, which is whatever paysTo says.
func f03Entry(hash []byte, paysTo *string) func() map[string]any {
	return func() map[string]any {
		return map[string]any{
			"id": f03HtlcID, "timeLocked": f03Attacker, "hashLocked": *paysTo,
			"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
			"expirationTime": time.Now().Add(20 * time.Hour).Unix(),
			"hashType":       znn.HashTypeSHA256, "keyMaxSize": 32,
			"hashLock": base64.StdEncoding.EncodeToString(hash),
		}
	}
}

// The same thing through the manager, against a node: the counterparty's HTLC
// matches every term this swap recorded -- hashlock, token, amount, expiry --
// and pays THEM. With no address of this user's own on the swap, it must be
// refused, not pending; once the address is added it must be refused by name;
// and an HTLC that pays this user must then verify.
func TestIncomingHtlcNeedsARecipientAndAnAmount(t *testing.T) {
	hash := bytes.Repeat([]byte{0xab}, 32)
	paysTo := f03Attacker
	node := zenonStubNode(t, f03Entry(hash, &paysTo), 8)
	m := &Manager{Store: NewStore(NewMemStorage()), Znn: znn.New(node.URL), Network: "regtest"}
	// The Bitcoin initiator who receives ZNN: the counterparty's HTLC is the
	// incoming one, and it has to pay this user. Created without a Zenon
	// address of their own, which the form allows.
	sw := &Swap{
		ID: "abcdef0123456700", Network: "regtest", Role: RoleInitiator, Leg: LegSend,
		State: StateFunded, SecretHash: hash, AmountSats: 400_000,
		LockTime: time.Now().Add(48 * time.Hour).Unix(),
		Zenon:    ZenonLeg{PeerAddress: f03Attacker, AmountDisplay: "10"},
	}
	if err := m.Store.Save(sw); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, _, err := m.VerifyZenon(t.Context(), sw.ID, f03HtlcID)
	if err == nil {
		t.Fatal("an HTLC paying the counterparty verified on a swap with no address of its own")
	}
	if !strings.Contains(err.Error(), "no Zenon address of your own") {
		t.Errorf("the refusal does not say what is missing: %v", err)
	}
	if got.Zenon.Verified || got.Zenon.VerifyPending {
		t.Errorf("verified=%v pending=%v after a refusal for a missing term; want neither",
			got.Zenon.Verified, got.Zenon.VerifyPending)
	}

	// The address is added. It cannot be adopted from what the entry pays --
	// that is the attacker's -- so it comes from the user, and the HTLC is now
	// refused by name.
	if _, err := m.SetZenonTerms(t.Context(), sw.ID, f03Mine, "", ""); err != nil {
		t.Fatalf("SetZenonTerms: %v", err)
	}
	_, _, err = m.VerifyZenon(t.Context(), sw.ID, f03HtlcID)
	if err == nil || !strings.Contains(err.Error(), "hashLocked address is "+f03Attacker) {
		t.Errorf("an HTLC paying the attacker was not refused by name: %v", err)
	}

	// An HTLC that pays this user, with every term on the swap: verified.
	paysTo = f03Mine
	got, _, err = m.VerifyZenon(t.Context(), sw.ID, f03HtlcID)
	if err != nil {
		t.Fatalf("an HTLC paying this user on a complete swap was refused: %v", err)
	}
	if !got.Zenon.Verified {
		t.Error("verified flag not set")
	}

	// With the amount blank, or zero, an HTLC is refused for that.
	for i, amount := range []string{"", "0", "0.00"} {
		m2 := &Manager{Store: NewStore(NewMemStorage()), Znn: m.Znn, Network: m.Network}
		noAmount := &Swap{
			ID: fmt.Sprintf("abcdef012345671%d", i), Network: "regtest", Role: RoleInitiator, Leg: LegSend,
			State: StateFunded, SecretHash: hash, AmountSats: 400_000,
			LockTime: time.Now().Add(48 * time.Hour).Unix(),
			Zenon:    ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: amount},
		}
		if err := m2.Store.Save(noAmount); err != nil {
			t.Fatalf("Save: %v", err)
		}
		got, _, err = m2.VerifyZenon(t.Context(), noAmount.ID, f03HtlcID)
		if err == nil || !strings.Contains(err.Error(), "Zenon amount") {
			t.Errorf("amount %q: an HTLC verified anyway: %v", amount, err)
		}
		if got != nil && got.Zenon.VerifyPending {
			t.Errorf("amount %q: recorded as pending rather than refused", amount)
		}
	}
}

// The other direction: this user created the HTLC and it must pay the
// counterparty. With no counterparty address recorded there is nothing to hold
// it to, and a verdict would release the id over a session as verified.
func TestOwnHtlcNeedsTheCounterpartysAddress(t *testing.T) {
	hash := bytes.Repeat([]byte{0xab}, 32)
	paysTo := f03Attacker
	node := zenonStubNode(t, f03Entry(hash, &paysTo), 8)
	m := &Manager{Store: NewStore(NewMemStorage()), Znn: znn.New(node.URL), Network: "regtest"}
	sw := &Swap{
		ID: "abcdef0123456733", Network: "regtest", Role: RoleInitiator, Leg: LegReceive,
		SecretHash: hash, Zenon: ZenonLeg{SelfAddress: f03Mine, AmountDisplay: "10"},
	}
	if err := m.Store.Save(sw); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, _, err := m.VerifyZenon(t.Context(), sw.ID, f03HtlcID)
	if err == nil || !strings.Contains(err.Error(), "no Zenon address for the counterparty") {
		t.Errorf("an own HTLC verified with no counterparty address: %v", err)
	}
	if got != nil && (got.Zenon.Verified || got.Zenon.VerifyPending) {
		t.Error("refused, but recorded as verified or pending")
	}
}

// A verdict stored by the release that had this finding survives an upgrade in
// localStorage and in a backup, and `verified` is what the unlock trusts. So it
// is withdrawn on load, the unlock refuses over missing terms regardless, and
// even a complete, verified record is checked against the node again before
// the preimage goes into a block.
func TestStaleVerdictsDoNotUnlock(t *testing.T) {
	// A real secret and its hash: a backup import checks that they agree.
	secret, hash, err := NewSecret()
	if err != nil {
		t.Fatalf("NewSecret: %v", err)
	}
	paysTo := f03Attacker
	node := zenonStubNode(t, f03Entry(hash, &paysTo), 8)
	m := &Manager{Store: NewStore(NewMemStorage()), Znn: znn.New(node.URL), Network: "regtest"}

	// What the old release could have written: verified, with no own address.
	stale := &Swap{
		ID: "abcdef0123456744", Network: "regtest", Role: RoleInitiator, Leg: LegSend,
		State: StateFunded, Key: mustKey(t), Secret: secret, SecretHash: hash, AmountSats: 400_000,
		LockTime: time.Now().Add(48 * time.Hour).Unix(),
		Zenon: ZenonLeg{PeerAddress: f03Attacker, AmountDisplay: "10", HtlcID: f03HtlcID,
			Verified: true},
	}
	if err := m.Store.Save(stale); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := m.Store.Load(stale.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Zenon.Verified || loaded.Zenon.VerifyPending {
		t.Error("a verdict reached against incomplete terms survived a load")
	}
	if !strings.Contains(loaded.Zenon.VerifyError, "earlier release") {
		t.Errorf("the withdrawal is not explained: %q", loaded.Zenon.VerifyError)
	}
	// The same record through a backup.
	backup, err := m.Store.Export()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	fresh := &Manager{Store: NewStore(NewMemStorage()), Znn: m.Znn, Network: "regtest"}
	if _, _, _, err := fresh.Store.Import(backup); err != nil {
		t.Fatalf("Import: %v", err)
	}
	imported, err := fresh.Store.Load(stale.ID)
	if err != nil {
		t.Fatalf("Load after import: %v", err)
	}
	if imported.Zenon.Verified {
		t.Error("a stale verdict survived export and import")
	}

	// planUnlock, handed the record as the old release left it in memory:
	// refused over the missing term before anything else.
	plan := &walletBlockPlan{Block: newWalletBlock(69, f03Mine)}
	err = planUnlock(t.Context(), m, stale, f03Mine, plan)
	if err == nil || !strings.Contains(err.Error(), "no Zenon address of your own") {
		t.Errorf("an unlock was planned over a missing term: %v", err)
	}
	if plan.Block.Data != "" {
		t.Error("the preimage was packed into the block")
	}

	// A complete record whose stored verdict is stale in the other way: the
	// entry has changed since. Verified says yes; the node, asked again, says
	// the HTLC pays the attacker.
	complete := &Swap{
		ID: "abcdef0123456755", Network: "regtest", Role: RoleInitiator, Leg: LegSend,
		State: StateFunded, Key: mustKey(t), Secret: secret, SecretHash: hash, AmountSats: 400_000,
		LockTime: time.Now().Add(48 * time.Hour).Unix(),
		Zenon: ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10",
			HtlcID: f03HtlcID, Verified: true},
	}
	plan = &walletBlockPlan{Block: newWalletBlock(69, f03Mine)}
	err = planUnlock(t.Context(), m, complete, f03Mine, plan)
	if err == nil || !strings.Contains(err.Error(), "does not pass verification now") {
		t.Errorf("an unlock was planned on a stale verified flag: %v", err)
	}
	if plan.Block.Data != "" {
		t.Error("the preimage was packed into the block")
	}
	// And once the entry really pays this user, the unlock is planned.
	paysTo = f03Mine
	plan = &walletBlockPlan{Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, complete, f03Mine, plan); err != nil {
		t.Fatalf("a good unlock was refused: %v", err)
	}
	if plan.Block.Data == "" {
		t.Error("no data in the unlock block")
	}
}

// Terms are filled in where blank and never changed where not: a term that can
// be edited after the fact is one that can be edited to match whatever the
// counterparty locked. Filling one in un-verifies the leg. An amount is
// checked against the token before it becomes immutable.
func TestZenonTermsFillBlanksOnly(t *testing.T) {
	node := zenonStubNode(t, func() map[string]any { return nil }, 8)
	m := &Manager{Store: NewStore(NewMemStorage()), Znn: znn.New(node.URL), Network: "regtest"}
	sw := &Swap{ID: "abcdef0123456722", Network: "regtest", Role: RoleInitiator, Leg: LegSend,
		Zenon: ZenonLeg{PeerAddress: f03Attacker, HtlcID: "9f", Verified: true}}
	if err := m.Store.Save(sw); err != nil {
		t.Fatalf("Save: %v", err)
	}
	ctx := t.Context()
	if _, err := m.SetZenonTerms(ctx, sw.ID, "not-an-address", "", ""); err == nil {
		t.Error("an unparseable address was accepted")
	}
	for _, bad := range []string{"10\nprintf PWNED", "0", "00.0", "1e3"} {
		if _, err := m.SetZenonTerms(ctx, sw.ID, "", "", bad); err == nil {
			t.Errorf("amount %q was accepted", bad)
		}
	}
	// More decimal places than the token has.
	if _, err := m.SetZenonTerms(ctx, sw.ID, "", "", "1.123456789"); err == nil ||
		!strings.Contains(err.Error(), "decimal places") {
		t.Errorf("an amount the token cannot represent was accepted: %v", err)
	}
	// No node: the precision cannot be checked, so the amount is refused.
	noNode := &Manager{Store: m.Store, Network: "regtest"}
	if _, err := noNode.SetZenonTerms(ctx, sw.ID, "", "", "10"); err == nil ||
		!strings.Contains(err.Error(), "Zenon node") {
		t.Errorf("an amount was recorded with no node to check it against: %v", err)
	}
	got, err := m.SetZenonTerms(ctx, sw.ID, f03Mine, "", "10")
	if err != nil {
		t.Fatalf("filling blanks: %v", err)
	}
	if got.Zenon.SelfAddress != f03Mine || got.Zenon.AmountDisplay != "10" {
		t.Errorf("blanks not filled: %+v", got.Zenon)
	}
	if got.Zenon.Verified {
		t.Error("the leg stayed verified after its terms changed")
	}
	if _, err := m.SetZenonTerms(ctx, sw.ID, f03Attacker, "", ""); err == nil ||
		!strings.Contains(err.Error(), "cannot be changed") {
		t.Errorf("an agreed address was changed: %v", err)
	}
	if _, err := m.SetZenonTerms(ctx, sw.ID, "", f03Mine, ""); err == nil ||
		!strings.Contains(err.Error(), "cannot be changed") {
		t.Errorf("the counterparty's agreed address was changed: %v", err)
	}
	if _, err := m.SetZenonTerms(ctx, sw.ID, "", "", "11"); err == nil ||
		!strings.Contains(err.Error(), "cannot be changed") {
		t.Errorf("the agreed amount was changed: %v", err)
	}
	// Resubmitting what is already there is not a change.
	if _, err := m.SetZenonTerms(ctx, sw.ID, f03Mine, f03Attacker, "10"); err != nil {
		t.Errorf("resubmitting the same terms was refused: %v", err)
	}
}

// The nit from review: an HTLC the node cannot answer for leaves the block
// empty. And a zero recorded before the rule is repairable, not stuck.
func TestUnlockLookupFailureAndZeroRepair(t *testing.T) {
	secret, hash, err := NewSecret()
	if err != nil {
		t.Fatalf("NewSecret: %v", err)
	}
	// A node with no such entry.
	node := zenonStubNode(t, func() map[string]any { return nil }, 8)
	m := &Manager{Store: NewStore(NewMemStorage()), Znn: znn.New(node.URL), Network: "regtest"}
	sw := &Swap{
		ID: "abcdef0123456766", Network: "regtest", Role: RoleInitiator, Leg: LegSend,
		State: StateFunded, Key: mustKey(t), Secret: secret, SecretHash: hash, AmountSats: 400_000,
		LockTime: time.Now().Add(48 * time.Hour).Unix(),
		Zenon: ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10",
			HtlcID: f03HtlcID, Verified: true},
	}
	plan := &walletBlockPlan{Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, sw, f03Mine, plan); err == nil ||
		!strings.Contains(err.Error(), "could not re-read") {
		t.Errorf("an unlock was planned though the entry could not be read: %v", err)
	}
	if plan.Block.Data != "" {
		t.Error("the preimage was packed into the block")
	}

	// A zero amount, as an older record could hold it: missing, withdrawn on
	// load, and replaceable -- the one way an agreed term may move, because
	// zero was never a term.
	zero := &Swap{ID: "abcdef0123456777", Network: "regtest", Role: RoleInitiator, Leg: LegSend,
		Key: mustKey(t), SecretHash: hash,
		Zenon: ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "0.00",
			HtlcID: f03HtlcID, Verified: true}}
	if err := m.Store.Save(zero); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := m.Store.Load(zero.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Zenon.Verified {
		t.Error("a verdict over a zero amount survived a load")
	}
	if ms := loaded.MissingZenonTerms(); len(ms) != 1 || ms[0].Key != "amount" {
		t.Errorf("a zero amount is not reported as the missing term: %+v", ms)
	}
	got, err := m.SetZenonTerms(t.Context(), zero.ID, "", "", "10")
	if err != nil {
		t.Fatalf("a zero amount could not be repaired: %v", err)
	}
	if got.Zenon.AmountDisplay != "10" || len(got.MissingZenonTerms()) != 0 {
		t.Errorf("repair did not take: %+v", got.Zenon)
	}

	// And zero is refused at both doors it could come in by.
	if _, err := m.Create(CreateParams{Role: RoleInitiator, Leg: LegSend, AmountSats: 400_000,
		DestAddr: regtestDest, ZenonAmount: "0"}); err == nil || !strings.Contains(err.Error(), "zero") {
		t.Errorf("a zero amount was accepted at create: %v", err)
	}
	offer := Offer{Version: 1, Network: "regtest", FromRole: RoleInitiator, BTCLeg: LegSend,
		SecretHash: strings.Repeat("ab", 32), PKH: strings.Repeat("cd", 20), AmountSats: 400_000,
		ZenonAmt: "00.0"}
	enc, err := offer.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := DecodeOffer(enc); err == nil || !strings.Contains(err.Error(), "zero") {
		t.Errorf("a zero amount was accepted in an offer: %v", err)
	}
}

// An offer's Zenon address and token are held to their shape at the door,
// like its amount: every field that can reach a printed command is a
// stranger's input.
func TestOfferZenonFieldsAreValidatedAtDecode(t *testing.T) {
	base := Offer{Version: 1, Network: "regtest", FromRole: RoleInitiator, BTCLeg: LegSend,
		SecretHash: strings.Repeat("ab", 32), PKH: strings.Repeat("cd", 20), AmountSats: 400_000}
	good := base
	good.ZenonAddr, good.ZenonToken = f03Mine, znn.ZnnTokenStandard
	enc, _ := good.Encode()
	if _, err := DecodeOffer(enc); err != nil {
		t.Errorf("a well-formed offer was refused: %v", err)
	}
	for name, bad := range map[string]Offer{
		"address with shell syntax":  func() Offer { o := base; o.ZenonAddr = "z1$(id)"; return o }(),
		"address that is not bech32": func() Offer { o := base; o.ZenonAddr = "not an address"; return o }(),
		"token with shell syntax":    func() Offer { o := base; o.ZenonToken = "zts1`id`"; return o }(),
	} {
		enc, _ := bad.Encode()
		if _, err := DecodeOffer(enc); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Reusing a secret hash across two swaps lets a malicious initiator create one
// Zenon HTLC and have it verify on both swaps, collecting two Bitcoin payments
// for one single-use Zenon lock. Create must refuse duplicate hashes (including
// against archived swaps), and VerifyZenon / FindZenonHtlc must refuse an HTLC
// id already claimed by another swap (while an unrelated failed verification on
// another swap must not block the real owner).
func TestSecretHashAndHtlcIDAreSingleUseAcrossSwaps(t *testing.T) {
	_, hash, _ := NewSecret()
	hashHex := hex.EncodeToString(hash)
	const htlcID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	now := time.Now().Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}
		switch req.Method {
		case "embedded.htlc.getById":
			reply(&znn.HtlcInfo{
				ID:             htlcID,
				TimeLocked:     f03Attacker,
				HashLocked:     f03Mine,
				TokenStandard:  znn.ZnnTokenStandard,
				Amount:         "1000000000",
				ExpirationTime: now + int64((72*time.Hour)/time.Second),
				HashType:       znn.HashTypeSHA256,
				KeyMaxSize:     32,
				HashLock:       base64.StdEncoding.EncodeToString(hash),
			})
		case "ledger.getFrontierMomentum":
			reply(&znn.Momentum{Height: 100, Timestamp: now, ChainIdentifier: 1})
		case "embedded.token.getByZts":
			reply(&znn.Token{
				Name: "Zenon", Symbol: "ZNN",
				TokenStandard: znn.ZnnTokenStandard, Decimals: 8,
			})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(srv.Close)

	m := newManager(t, &stubBackend{feeRate: 2})
	m.Znn = znn.New(srv.URL)

	// First participant swap with hash succeeds.
	swA, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hashHex,
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create A: %v", err)
	}

	// A second swap reusing the same secret hash must be refused.
	if _, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hashHex,
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	}); err == nil {
		t.Fatal("Create accepted a second swap reusing the same secret hash")
	}

	// Archiving A must still prevent secret hash reuse.
	if _, err := m.Archive(swA.ID, true); err != nil {
		t.Fatalf("Archive A: %v", err)
	}
	if _, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hashHex,
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	}); err == nil {
		t.Fatal("Create accepted a duplicate secret hash after the first swap was archived")
	}

	// An unrelated swap whose verification of htlcID FAILED (wrong hashlock)
	// must NOT block swA from verifying its own real htlcID.
	_, otherHash, _ := NewSecret()
	swOther, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(otherHash),
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create other: %v", err)
	}
	if _, _, verr := m.VerifyZenon(t.Context(), swOther.ID, htlcID); verr == nil {
		t.Fatal("unrelated swap verified against wrong hashlock")
	}

	// Now swA verifies htlcID cleanly.
	if _, _, err := m.VerifyZenon(t.Context(), swA.ID, htlcID); err != nil {
		t.Fatalf("VerifyZenon A failed after unrelated swap's failed attempt: %v", err)
	}

	// Seed a legacy/imported second swap sharing hash (as if from an older
	// release) and prove VerifyZenon refuses to verify the already-claimed id.
	keyB, _ := NewSwapKey()
	swB := &Swap{
		ID: "bbbbbbbbbbbbbbbb", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		Network: "regtest", Role: RoleParticipant, Leg: LegSend, State: StateDraft,
		Key: keyB, SecretHash: hash, AmountSats: 100_000, DestAddr: regtestDest,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HashType: znn.HashTypeSHA256, KeyMaxSize: SecretSize,
		},
	}
	if err := m.Store.Save(swB); err != nil {
		t.Fatalf("Save legacy B: %v", err)
	}
	if _, _, err := m.VerifyZenon(t.Context(), swB.ID, htlcID); err == nil {
		t.Fatal("VerifyZenon allowed a second swap to verify an already-claimed HTLC id")
	}
	reloadedB, _ := m.Store.Load(swB.ID)
	if reloadedB.Zenon.Verified {
		t.Fatal("swap B became Verified despite HTLC id already claimed by swap A")
	}

	// Importing a backup containing a duplicate Verified verdict for htlcID
	// still imports the swap (preserving its key) but withdraws Verified.
	keyC, _ := NewSwapKey()
	swC := &Swap{
		ID: "cccccccccccccccc", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		Network: "regtest", Role: RoleParticipant, Leg: LegSend, State: StateDraft,
		Key: keyC, SecretHash: hash, AmountSats: 100_000, DestAddr: regtestDest,
		Zenon: ZenonLeg{
			HtlcID: htlcID, Verified: true,
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HashType: znn.HashTypeSHA256, KeyMaxSize: SecretSize,
		},
	}
	backup, _ := json.Marshal(map[string]any{"swaps": []*Swap{swC}})
	added, _, rejected, err := m.Store.Import(backup)
	if err != nil || added != 1 || rejected != 0 {
		t.Fatalf("Import C: added=%d rejected=%d err=%v", added, rejected, err)
	}
	gotC, err := m.Store.Load(swC.ID)
	if err != nil {
		t.Fatalf("Load C: %v", err)
	}
	if gotC.Zenon.Verified {
		t.Fatal("Import preserved duplicate Verified verdict for an already-claimed HTLC id")
	}

	// 0x-prefixed HTLC id must also be recognised as already claimed by swA.
	if _, _, err := m.VerifyZenon(t.Context(), swB.ID, "0x"+strings.ToUpper(htlcID)); err == nil {
		t.Fatal("VerifyZenon allowed 0x-prefixed duplicate of an already-claimed HTLC id")
	}
}

// Covers all review findings on HTLC id claims:
//  1. Pre-upgrade duplicate Verified verdicts in localStorage: Load/List keep
//     only the funded/higher-priority swap's verdict and withdraw the duplicate.
//  2. Hostile peer sending a failing HTLC id to a receive-leg swap does not
//     claim that id or block the legitimate owner or handleWalletSent.
//  3. A failing HTLC id sent to a verified swap cannot overwrite HtlcID to
//     release its claim.
//  4. Exporting newest-first and re-importing prefers the funded older swap
//     over an unfunded newer duplicate (and also withdraws VerifyPending).
//  5. FindZenonHtlc skips an HTLC id already claimed by another swap.
func TestHtlcClaimPriorityProtectionAndFindSkip(t *testing.T) {
	_, hash, _ := NewSecret()
	_, otherHash, _ := NewSecret()
	const (
		htlcX = "1111111111111111111111111111111111111111111111111111111111111111"
		htlcY = "2222222222222222222222222222222222222222222222222222222222222222"
	)
	now := time.Now().Unix()
	createPayload := append([]byte{0x1a, 0x2b, 0x3c, 0x4d}, append(make([]byte, 96), hash...)...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}
		switch req.Method {
		case "embedded.htlc.getById":
			id, _ := req.Params[0].(string)
			hl := hash
			if strings.EqualFold(id, htlcY) {
				hl = otherHash
			}
			reply(&znn.HtlcInfo{
				ID: id, TimeLocked: f03Attacker, HashLocked: f03Mine,
				TokenStandard: znn.ZnnTokenStandard, Amount: "1000000000",
				ExpirationTime: now + int64((72*time.Hour)/time.Second),
				HashType:       znn.HashTypeSHA256, KeyMaxSize: 32,
				HashLock: base64.StdEncoding.EncodeToString(hl),
			})
		case "ledger.getFrontierMomentum":
			reply(&znn.Momentum{Height: 100, Timestamp: now, ChainIdentifier: 1})
		case "embedded.token.getByZts":
			reply(&znn.Token{Name: "Zenon", Symbol: "ZNN", TokenStandard: znn.ZnnTokenStandard, Decimals: 8})
		case "ledger.getAccountBlocksByPage":
			reply(map[string]any{
				"count": 1, "more": false,
				"list": []*znn.AccountBlock{{
					Hash: htlcX, Address: f03Attacker, ToAddress: znn.HtlcContractAddress,
					Data: base64.StdEncoding.EncodeToString(createPayload),
				}},
			})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(srv.Close)

	m := newManager(t, &stubBackend{feeRate: 2})
	m.Znn = znn.New(srv.URL)

	// 1 & 4: Pre-upgrade store with older funded swap A and newer unfunded swap B
	// both persisted as Verified on htlcX. Load, List, and Export->Import must
	// all keep A verified and withdraw B's verdict.
	keyA, _ := NewSwapKey()
	keyB, _ := NewSwapKey()
	tOld := time.Now().UTC().Add(-2 * time.Hour)
	tNew := time.Now().UTC().Add(-1 * time.Hour)
	swA := &Swap{
		ID: "aaaaaaaaaaaaaaaa", CreatedAt: tOld, UpdatedAt: tOld,
		Network: "regtest", Role: RoleParticipant, Leg: LegSend, State: StateFunded,
		Key: keyA, SecretHash: hash, AmountSats: 100_000, DestAddr: regtestDest,
		Funding: &FundingOutput{TxID: strings.Repeat("aa", 32), Vout: 0, Value: 100_000},
		Zenon: ZenonLeg{
			HtlcID: htlcX, Verified: true, SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10", HashType: 1, KeyMaxSize: 32,
		},
	}
	swB := &Swap{
		ID: "bbbbbbbbbbbbbbbb", CreatedAt: tNew, UpdatedAt: tNew,
		Network: "regtest", Role: RoleParticipant, Leg: LegSend, State: StateAwaitingFunding,
		Key: keyB, SecretHash: hash, AmountSats: 100_000, DestAddr: regtestDest,
		Zenon: ZenonLeg{
			HtlcID: htlcX, Verified: true, VerifyPending: true, SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10", HashType: 1, KeyMaxSize: 32,
		},
	}
	if err := m.Store.Save(swA); err != nil {
		t.Fatalf("Save A: %v", err)
	}
	if err := m.Store.Save(swB); err != nil {
		t.Fatalf("Save B: %v", err)
	}
	loadedA, _ := m.Store.Load(swA.ID)
	loadedB, _ := m.Store.Load(swB.ID)
	if !loadedA.Zenon.Verified {
		t.Fatal("older funded swap A lost its Verified verdict on Load")
	}
	if loadedB.Zenon.Verified || loadedB.Zenon.VerifyPending {
		t.Fatal("newer unfunded duplicate swap B kept Verified/VerifyPending on Load")
	}

	// Export (newest-first!) -> Import into fresh store must keep A verified and withdraw B.
	rawBackup, err := m.Store.Export()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	freshStore := NewStore(NewMemStorage())
	if added, _, rejected, err := freshStore.Import(rawBackup); err != nil || added != 2 || rejected != 0 {
		t.Fatalf("Import: added=%d rejected=%d err=%v", added, rejected, err)
	}
	impA, _ := freshStore.Load(swA.ID)
	impB, _ := freshStore.Load(swB.ID)
	if !impA.Zenon.Verified {
		t.Fatal("funded swap A lost Verified after newest-first Export->Import")
	}
	if impB.Zenon.Verified || impB.Zenon.VerifyPending {
		t.Fatal("unfunded duplicate swap B kept Verified/VerifyPending after Export->Import")
	}

	// 3: Sending a failing HTLC id (htlcY, wrong hashlock) to verified swap A
	// must NOT overwrite A's HtlcID or release A's claim on htlcX.
	if _, _, verr := m.VerifyZenon(t.Context(), swA.ID, htlcY); verr == nil {
		t.Fatal("VerifyZenon accepted wrong-hashlock htlcY on swap A")
	}
	afterA, _ := m.Store.Load(swA.ID)
	if !afterA.Zenon.Verified || afterA.Zenon.HtlcID != htlcX {
		t.Fatalf("failing htlcY overwrote verified swap A: htlc=%q verified=%v",
			afterA.Zenon.HtlcID, afterA.Zenon.Verified)
	}
	// Because A kept its claim on htlcX, B still cannot verify or find htlcX.
	if _, _, err := m.VerifyZenon(t.Context(), swB.ID, htlcX); err == nil {
		t.Fatal("swap B verified htlcX after failing htlcY was sent to A")
	}
	if _, _, err := m.FindZenonHtlc(t.Context(), swB.ID); err == nil || !strings.Contains(err.Error(), "already recorded on swap") {
		t.Fatalf("FindZenonHtlc did not skip already-claimed htlcX: %v", err)
	}

	// 2: A failed verification on a receive-leg swap must NOT claim the id or
	// block another swap from verifying or walletSent from recording it.
	m2 := newManager(t, &stubBackend{feeRate: 2})
	m2.Znn = m.Znn
	recvOther, err := m2.Create(CreateParams{
		Role: RoleParticipant, Leg: LegReceive, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(otherHash),
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create recvOther: %v", err)
	}
	if _, _, verr := m2.VerifyZenon(t.Context(), recvOther.ID, htlcX); verr == nil {
		t.Fatal("recvOther verified wrong-hashlock htlcX")
	}
	afterRecvOther, _ := m2.Store.Load(recvOther.ID)
	if afterRecvOther.Zenon.HtlcID != "" {
		t.Fatalf("wrong-hashlock htlcX was stored on recvOther: %q", afterRecvOther.Zenon.HtlcID)
	}
	legit, err := m2.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(hash),
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create legit: %v", err)
	}
	if _, _, err := m2.VerifyZenon(t.Context(), legit.ID, "0x"+strings.ToUpper(htlcX)); err != nil {
		t.Fatalf("failed verification on receive-leg swap blocked legit VerifyZenon: %v", err)
	}
	// A 0x-prefixed duplicate of the same HTLC id must still be refused on a
	// third swap.
	_, thirdHash, _ := NewSecret()
	third, err := m2.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(thirdHash),
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create third: %v", err)
	}
	if _, _, err := m2.VerifyZenon(t.Context(), third.ID, htlcX); err == nil {
		t.Fatal("VerifyZenon allowed duplicate htlcX after 0x-prefixed claim")
	}

	// 4: Withdrawn pre-upgrade duplicate verdict is persisted so deleting the
	// winner does NOT resurrect the loser's Verified flag.
	if err := m.Store.Delete(swA.ID); err != nil {
		t.Fatalf("Delete winner swA: %v", err)
	}
	afterDeleteB, err := m.Store.Load(swB.ID)
	if err != nil {
		t.Fatalf("Load loser swB after winner deleted: %v", err)
	}
	if afterDeleteB.Zenon.Verified || afterDeleteB.Zenon.VerifyPending {
		t.Fatalf("withdrawn duplicate swB resurrected Verified=%v VerifyPending=%v after winner deleted",
			afterDeleteB.Zenon.Verified, afterDeleteB.Zenon.VerifyPending)
	}

	// 5: A live funded swap must outrank a refunded swap claiming the same HTLC id.
	mRank := newManager(t, &stubBackend{feeRate: 2})
	t0 := time.Now().Add(-2 * time.Hour)
	refundedSw := &Swap{
		ID: "001122334455aa10", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateRefunded, CreatedAt: t0, SecretHash: hash, AmountSats: 100_000,
		Funding: &FundingOutput{TxID: strings.Repeat("77", 32), Vout: 0, Value: 100_000},
		Zenon: ZenonLeg{
			HtlcID: htlcX, Verified: true, SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10",
		},
	}
	liveFundedSw := &Swap{
		ID: "001122334455aa11", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateFunded, CreatedAt: t0.Add(time.Minute), SecretHash: hash, AmountSats: 100_000,
		Funding: &FundingOutput{TxID: strings.Repeat("88", 32), Vout: 0, Value: 100_000},
		Zenon: ZenonLeg{
			HtlcID: htlcX, Verified: true, SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10",
		},
	}
	if err := mRank.Store.Save(refundedSw); err != nil {
		t.Fatalf("Save refundedSw: %v", err)
	}
	if err := mRank.Store.Save(liveFundedSw); err != nil {
		t.Fatalf("Save liveFundedSw: %v", err)
	}
	gotLive, _ := mRank.Store.Load(liveFundedSw.ID)
	gotRef, _ := mRank.Store.Load(refundedSw.ID)
	if !gotLive.Zenon.Verified {
		t.Fatal("live funded swap lost Verified to a refunded swap")
	}
	if gotRef.Zenon.Verified {
		t.Fatal("refunded swap kept Verified over a live funded swap")
	}
}

// Exercises the remaining round-2 edge cases:
//  1. fate.Existed preimage recovery must NEVER replace an existing HtlcID (so
//     a peer cannot hijack an unrelated id via UnlockSeen), and when HtlcID is
//     empty it adopts the id only if its create block carries sw.SecretHash.
//  2. handleWalletSent records PublishedByWallet; a dead/never-landed wallet
//     create on our own leg can be replaced by a verified znn-cli HTLC, whereas
//     a live wallet-published HTLC cannot be replaced.
//  3. A wrong-hashlock HTLC sent to a swap that already has an unclaimed HtlcID
//     must not overwrite its observed expiry/amount fields.
//  4. AuditContract refuses adopting a secret hash already used by another swap.
//  5. Concurrent VerifyZenon calls on two swaps for one HTLC id let at most one win.
func TestHtlcFateOverwriteWalletReplacementAndConcurrency(t *testing.T) {
	secret1, hash1, _ := NewSecret()
	_, hash2, _ := NewSecret()
	const (
		htlcX      = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
		htlcY      = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
		deadWallet = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
		ownCliHTLC = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
		raceHTLC   = "e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5"
	)
	now := time.Now().Unix()
	unlockPayload, err := znn.PackUnlock(bytes.Repeat([]byte{0xa1}, 32), secret1)
	if err != nil {
		t.Fatalf("PackUnlock: %v", err)
	}
	createData2 := append([]byte{0x1a, 0x2b, 0x3c, 0x4d}, append(make([]byte, 96), hash2...)...)

	htlcYLive := false
	deadWalletLive := false
	var mu sync.Mutex
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}
		notFound := func() {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32000, "message": "data non existent"},
			})
		}
		switch req.Method {
		case "embedded.htlc.getById":
			var id string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &id)
			}
			mu.Lock()
			yLive, dLive := htlcYLive, deadWalletLive
			mu.Unlock()
			switch id {
			case htlcY:
				if !yLive {
					notFound()
					return
				}
				reply(map[string]any{
					"id": htlcY, "timeLocked": f03Attacker, "hashLocked": f03Mine,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": now + 10*3600, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash2),
				})
			case deadWallet:
				if !dLive {
					notFound()
					return
				}
				reply(map[string]any{
					"id": deadWallet, "timeLocked": f03Mine, "hashLocked": f03Attacker,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": now + 10*3600, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash1),
				})
			case ownCliHTLC:
				reply(map[string]any{
					"id": ownCliHTLC, "timeLocked": f03Mine, "hashLocked": f03Attacker,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": now + 10*3600, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash1),
				})
			case raceHTLC:
				reply(map[string]any{
					"id": raceHTLC, "timeLocked": f03Attacker, "hashLocked": f03Mine,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": now + 10*3600, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash1),
				})
			default:
				notFound()
			}
		case "ledger.getAccountBlockByHash":
			var h string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &h)
			}
			if h == htlcY {
				reply(&znn.AccountBlock{
					Hash: htlcY, Address: f03Attacker, ToAddress: znn.HtlcContractAddress,
					Data: base64.StdEncoding.EncodeToString(createData2),
				})
				return
			}
			reply(nil)
		case "ledger.getAccountBlocksByPage":
			var addr string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &addr)
			}
			if addr == f03Attacker {
				reply(map[string]any{
					"count": 1, "more": false,
					"list": []*znn.AccountBlock{{
						Hash: strings.Repeat("f1", 32), Address: f03Attacker,
						ToAddress: znn.HtlcContractAddress, BlockType: 2,
						Data: base64.StdEncoding.EncodeToString(unlockPayload),
					}},
				})
				return
			}
			reply(map[string]any{"count": 0, "more": false, "list": []*znn.AccountBlock{}})
		case "ledger.getFrontierMomentum":
			reply(map[string]any{"timestamp": now, "height": 100})
		case "embedded.token.getByZts":
			reply(map[string]any{"tokenStandard": znn.ZnnTokenStandard, "decimals": 8, "symbol": "ZNN"})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(node.Close)

	m := newManager(t, &stubBackend{feeRate: 2})
	m.Znn = znn.New(node.URL)

	// 1. fate.Existed on S1 (already owning verified htlcX) when peer sends
	// unconfirmed htlcY must save S1's recovered secret WITHOUT replacing
	// S1.Zenon.HtlcID with htlcY or blocking S2 from verifying htlcY later.
	s1, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegReceive, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(hash1),
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create s1: %v", err)
	}
	s1.Zenon.HtlcID = htlcX
	s1.Zenon.Verified = true
	s1.Zenon.PublishedByWallet = true
	if err := m.Store.Save(s1); err != nil {
		t.Fatalf("Save s1: %v", err)
	}
	gotS1, _, _ := m.VerifyZenon(t.Context(), s1.ID, htlcY)
	if gotS1 == nil || !bytes.Equal(gotS1.Secret, secret1) {
		t.Fatalf("fate.Existed did not preserve recovered secret: got=%+v", gotS1)
	}
	if gotS1.Zenon.HtlcID != htlcX {
		t.Fatalf("fate.Existed overwrote s1 HtlcID from %s to %s", htlcX, gotS1.Zenon.HtlcID)
	}
	mu.Lock()
	htlcYLive = true
	mu.Unlock()
	s2, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(hash2),
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create s2: %v", err)
	}
	if _, _, err := m.VerifyZenon(t.Context(), s2.ID, htlcY); err != nil {
		t.Fatalf("s1's fate.Existed blocked s2 from verifying htlcY: %v", err)
	}

	// 2. handleWalletSent records PublishedByWallet; a dead/unlanded wallet
	// create on our own leg can be replaced by verified ownCliHTLC, whereas a
	// live wallet-published HTLC cannot be replaced.
	a := &API{Store: NewStore(NewMemStorage())}
	swOwn := &Swap{
		ID: "001122334455cc01", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateFunded, SecretHash: hash1, AmountSats: 100_000,
		Zenon: ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10", TokenStandard: znn.ZnnTokenStandard},
	}
	if err := a.Store.Save(swOwn); err != nil {
		t.Fatalf("Save swOwn: %v", err)
	}
	sentBody, _ := json.Marshal(map[string]any{
		"id": swOwn.ID, "action": "create", "hash": deadWallet,
		"settings": map[string]any{"network": "regtest", "znnUrl": node.URL},
	})
	if _, err := handleWalletSent(t.Context(), a, sentBody); err != nil {
		t.Fatalf("handleWalletSent: %v", err)
	}
	afterSent, _ := a.Store.Load(swOwn.ID)
	if !afterSent.Zenon.PublishedByWallet || afterSent.Zenon.HtlcID != deadWallet {
		t.Fatalf("handleWalletSent did not set PublishedByWallet/HtlcID: %+v", afterSent.Zenon)
	}
	mOwn := &Manager{Store: a.Store, Chain: &stubBackend{feeRate: 2}, Znn: znn.New(node.URL), Network: "regtest"}
	// While deadWallet is LIVE on-chain, replacement must be refused.
	mu.Lock()
	deadWalletLive = true
	mu.Unlock()
	if _, _, err := mOwn.VerifyZenon(t.Context(), swOwn.ID, ownCliHTLC); err == nil {
		t.Fatal("VerifyZenon replaced a live wallet-published HTLC")
	}
	// When deadWallet is NOT in the contract (never landed), verified ownCliHTLC
	// replaces it cleanly.
	mu.Lock()
	deadWalletLive = false
	mu.Unlock()
	replaced, _, err := mOwn.VerifyZenon(t.Context(), swOwn.ID, ownCliHTLC)
	if err != nil || !replaced.Zenon.Verified || replaced.Zenon.HtlcID != ownCliHTLC || replaced.Zenon.PublishedByWallet {
		t.Fatalf("VerifyZenon failed to replace dead wallet create: sw=%+v err=%v", replaced, err)
	}

	// 3. Wrong-hashlock HTLC sent to a swap that already has an unclaimed HtlcID
	// must NOT overwrite its ExpirationTime or Amount.
	swUnclaimed := &Swap{
		ID: "001122334455cc02", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateFunded, SecretHash: hash1, AmountSats: 100_000,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10",
			HtlcID: ownCliHTLC, ExpirationTime: 123456, Amount: "999",
		},
	}
	mMixed := newManager(t, &stubBackend{feeRate: 2})
	mMixed.Znn = znn.New(node.URL)
	_ = mMixed.Store.Save(swUnclaimed)
	if _, _, verr := mMixed.VerifyZenon(t.Context(), swUnclaimed.ID, htlcY); verr == nil {
		t.Fatal("VerifyZenon accepted wrong-hashlock htlcY")
	}
	afterMixed, _ := mMixed.Store.Load(swUnclaimed.ID)
	if afterMixed.Zenon.HtlcID != ownCliHTLC || afterMixed.Zenon.ExpirationTime != 123456 || afterMixed.Zenon.Amount != "999" {
		t.Fatalf("wrong-hashlock htlcY clobbered existing unclaimed HTLC fields: %+v", afterMixed.Zenon)
	}

	// 4. AuditContract refuses adopting a secret hash already used by another swap.
	mAud := newManager(t, &stubBackend{feeRate: 2})
	refundKey := mustKey(t)
	_, err = mAud.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(hash1),
	})
	if err != nil {
		t.Fatalf("Create first hash1 swap: %v", err)
	}
	blankHashSw := &Swap{
		ID: "001122334455cc03", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateAwaitingFunding, Key: mustKey(t), AmountSats: 100_000, DestAddr: regtestDest,
	}
	if err := mAud.Store.Save(blankHashSw); err != nil {
		t.Fatalf("Save blankHashSw: %v", err)
	}
	cDup, err := BuildContract(refundKey.PKH, blankHashSw.Key.PKH, now+48*3600, hash1)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	if _, err := mAud.AuditContract(blankHashSw.ID, hex.EncodeToString(cDup)); err == nil {
		t.Fatal("AuditContract allowed adopting a secret hash already used by another swap")
	}

	// 5. Concurrent VerifyZenon on two swaps with the same HTLC id lets at most one win.
	mRace := newManager(t, &stubBackend{feeRate: 2})
	mRace.Znn = znn.New(node.URL)
	r1 := &Swap{
		ID: "001122334455dd01", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateAwaitingFunding, SecretHash: hash1, AmountSats: 100_000,
		Zenon: ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10", TokenStandard: znn.ZnnTokenStandard},
	}
	r2 := &Swap{
		ID: "001122334455dd02", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateAwaitingFunding, SecretHash: hash1, AmountSats: 100_000,
		Zenon: ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10", TokenStandard: znn.ZnnTokenStandard},
	}
	_ = mRace.Store.Save(r1)
	_ = mRace.Store.Save(r2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, swID := range []string{r1.ID, r2.ID} {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			<-start
			_, _, errs[idx] = mRace.VerifyZenon(t.Context(), id, raceHTLC)
		}(i, swID)
	}
	close(start)
	wg.Wait()
	r1After, _ := mRace.Store.Load(r1.ID)
	r2After, _ := mRace.Store.Load(r2.ID)
	verifiedCount := 0
	if r1After.Zenon.Verified {
		verifiedCount++
	}
	if r2After.Zenon.Verified {
		verifiedCount++
	}
	if verifiedCount != 1 {
		t.Fatalf("concurrent VerifyZenon resulted in %d verified swaps (errs=%v), want exactly 1",
			verifiedCount, errs)
	}
}
