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
	"sync/atomic"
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

	// With the amount blank, or zero, the same HTLC is refused for that.
	for i, amount := range []string{"", "0", "0.00"} {
		noAmount := &Swap{
			ID: fmt.Sprintf("abcdef012345671%d", i), Network: "regtest", Role: RoleInitiator, Leg: LegSend,
			State: StateFunded, SecretHash: hash, AmountSats: 400_000,
			LockTime: time.Now().Add(48 * time.Hour).Unix(),
			Zenon:    ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: amount},
		}
		if err := m.Store.Save(noAmount); err != nil {
			t.Fatalf("Save: %v", err)
		}
		got, _, err = m.VerifyZenon(t.Context(), noAmount.ID, f03HtlcID)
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

// Participant Bitcoin funding must be blocked until the initiator's Zenon HTLC
// exists, is verified, and has safe remaining life, and send-leg Bitcoin
// funding for either role must be blocked once the contract's own locktime is
// past or too close. Live btcFundingCheck must re-verify the HTLC on-chain and
// withdraw stale verdicts when the HTLC was reclaimed or is near expiry.
func TestBtcFundingBlockerAndLiveCheck(t *testing.T) {
	_, hash, _ := NewSecret()
	const htlcID = "abababababababababababababababababababababababababababababababab"
	now := time.Now().Unix()

	htlcLive := true
	htlcHTTP503 := false
	var waitUntilUnix atomic.Int64
	htlcExp := now + 30*3600
	htlcAmt := "1000000000"
	htlcExistedInLedger := true
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}
		switch req.Method {
		case "embedded.htlc.getById":
			if htlcHTTP503 {
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
			if !htlcLive {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32000, "message": "data non existent"},
				})
				return
			}
			reply(map[string]any{
				"id": htlcID, "timeLocked": f03Attacker, "hashLocked": f03Mine,
				"tokenStandard": znn.ZnnTokenStandard, "amount": htlcAmt,
				"expirationTime": htlcExp, "hashType": 1, "keyMaxSize": 32,
				"hashLock": base64.StdEncoding.EncodeToString(hash),
			})
		case "ledger.getAccountBlockByHash":
			if !htlcExistedInLedger {
				reply(nil)
				return
			}
			reply(map[string]any{"hash": htlcID, "toAddress": znn.HtlcContractAddress, "address": f03Attacker})
		case "ledger.getFrontierMomentum":
			reply(map[string]any{"timestamp": now, "height": 100})
		case "embedded.token.getByZts":
			if until := waitUntilUnix.Load(); until > 0 {
				for time.Now().Unix() < until {
					time.Sleep(25 * time.Millisecond)
				}
			}
			reply(map[string]any{"tokenStandard": znn.ZnnTokenStandard, "decimals": 8, "symbol": "ZNN"})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(node.Close)

	a := &API{Store: NewStore(NewMemStorage())}
	peerKey := mustKey(t)
	mkPart := func(id string, lock int64, z ZenonLeg) *Swap {
		myKey := mustKey(t)
		var contract []byte
		if lock > 0 {
			contract, _ = BuildContract(myKey.PKH, peerKey.PKH, lock, hash)
		}
		sw := &Swap{
			ID: id, Network: "regtest", Role: RoleParticipant, Leg: LegSend,
			State: StateAwaitingFunding, Key: myKey, CounterpartyPKH: peerKey.PKH,
			SecretHash: hash, AmountSats: 400_000, DestAddr: regtestDest,
			LockTime: lock, Contract: contract, ContractAddr: "2NtestContractAddr",
			Zenon: z,
		}
		if err := a.Store.Save(sw); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
		return sw
	}
	checkReqOpts := func(id, net, znnURL string, allowResend bool) ([]byte, error) {
		body, _ := json.Marshal(map[string]any{
			"id":          id,
			"allowResend": allowResend,
			"settings":    map[string]any{"network": net, "znnUrl": znnURL},
		})
		res, err := handleBtcFundingCheck(t.Context(), a, body)
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(res)
		return raw, nil
	}
	checkReq := func(id, znnURL string) ([]byte, error) {
		return checkReqOpts(id, "regtest", znnURL, false)
	}

	lockOK := now + 24*3600
	baseZ := ZenonLeg{SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10", TokenStandard: znn.ZnnTokenStandard}

	// 1. Participant with no Zenon HTLC -> blocked ("zenon_missing") in both
	// BtcFundingBlockerAt and view().
	swMissing := mkPart("bb01000000000001", lockOK, baseZ)
	if v := view(swMissing); v.BtcFundingBlockerReason != "zenon_missing" || v.BtcFundingBlocker == "" {
		t.Fatalf("missing HTLC view = (%q, %q), want zenon_missing", v.BtcFundingBlockerReason, v.BtcFundingBlocker)
	}
	if _, err := checkReq(swMissing.ID, node.URL); err == nil {
		t.Fatal("btcFundingCheck allowed funding with no Zenon HTLC")
	}

	// 2. Participant with unverified Zenon HTLC (WITH valid ExpirationTime set,
	// so ONLY !s.Zenon.Verified triggers!) -> blocked ("zenon_unverified").
	zUnv := baseZ
	zUnv.HtlcID = htlcID
	zUnv.ExpirationTime = htlcExp
	swUnv := mkPart("bb01000000000002", lockOK, zUnv)
	if r, _ := swUnv.BtcFundingBlockerAt(time.Unix(now, 0)); r != "zenon_unverified" {
		t.Fatalf("unverified HTLC (with ExpirationTime) reason = %q, want zenon_unverified", r)
	}
	if _, err := checkReq(swUnv.ID, node.URL); err == nil {
		t.Fatal("btcFundingCheck allowed funding with unverified Zenon HTLC")
	}

	// 3. Participant with stale Verified=true whose HTLC was reclaimed on chain
	// (existed in ledger, gone from contract) -> btcFundingCheck refuses AND
	// withdraws Verified with VerifyPending=false.
	zVer := baseZ
	zVer.HtlcID = htlcID
	zVer.Verified = true
	zVer.ExpirationTime = htlcExp
	swStale := mkPart("bb01000000000003", lockOK, zVer)
	htlcLive = false
	htlcExistedInLedger = true
	if _, err := checkReq(swStale.ID, node.URL); err == nil {
		t.Fatal("btcFundingCheck allowed funding after HTLC was reclaimed")
	}
	reloaded, _ := a.Store.Load(swStale.ID)
	if reloaded.Zenon.Verified || reloaded.Zenon.VerifyPending {
		t.Fatalf("reclaimed HTLC left verified=%v pending=%v, want false/false",
			reloaded.Zenon.Verified, reloaded.Zenon.VerifyPending)
	}
	// If the node has never seen the tx (lagging node, !fate.Existed), withdraw
	// Verified but keep VerifyPending=true so auto-refresh retries.
	swLag := mkPart("bb0100000000003b", lockOK, zVer)
	htlcExistedInLedger = false
	if _, err := checkReq(swLag.ID, node.URL); err == nil {
		t.Fatal("btcFundingCheck allowed funding against lagging node")
	}
	reloadedLag, _ := a.Store.Load(swLag.ID)
	if reloadedLag.Zenon.Verified || !reloadedLag.Zenon.VerifyPending {
		t.Fatalf("lagging node left verified=%v pending=%v, want false/true",
			reloadedLag.Zenon.Verified, reloadedLag.Zenon.VerifyPending)
	}

	// A transient HTTP 503 on getById (while the create tx exists in the ledger)
	// must NOT be classified as "no longer in the contract": it withdraws
	// Verified and keeps VerifyPending=true so auto-refresh retries.
	sw503 := mkPart("bb0100000000003c", lockOK, zVer)
	htlcLive = true
	htlcExistedInLedger = true
	htlcHTTP503 = true
	if _, err := checkReq(sw503.ID, node.URL); err == nil {
		t.Fatal("btcFundingCheck allowed funding on HTTP 503")
	} else if strings.Contains(err.Error(), "no longer in the contract") {
		t.Fatalf("HTTP 503 was misreported as reclaimed/unlocked: %v", err)
	}
	reloaded503, _ := a.Store.Load(sw503.ID)
	if reloaded503.Zenon.Verified || !reloaded503.Zenon.VerifyPending {
		t.Fatalf("HTTP 503 left verified=%v pending=%v, want false/true",
			reloaded503.Zenon.Verified, reloaded503.Zenon.VerifyPending)
	}
	htlcHTTP503 = false

	// 4. Live mismatch when stored record looks completely healthy (stored
	// ExpirationTime = now+30h, Verified=true), but LIVE node reports short
	// amount -> passes static check and is caught by live VerifyZenon!
	htlcLive = true
	htlcExistedInLedger = true
	htlcExp = now + 30*3600
	htlcAmt = "500000000" // 5 ZNN instead of agreed 10 ZNN
	swLiveBad := mkPart("bb01000000000004", lockOK, zVer)
	if r, d := swLiveBad.BtcFundingBlockerAt(time.Unix(now, 0)); r != "" {
		t.Fatalf("stored-healthy swap blocked statically: (%q, %q)", r, d)
	}
	if _, err := checkReq(swLiveBad.ID, node.URL); err == nil || !strings.Contains(err.Error(), "live re-check") {
		t.Fatalf("btcFundingCheck missed live amount mismatch: %v", err)
	}
	reloadedLive, _ := a.Store.Load(swLiveBad.ID)
	if reloadedLive.Zenon.Verified {
		t.Fatal("live VerifyZenon failure did not clear Verified on stored swap")
	}
	htlcAmt = "1000000000"

	// 4b. Static Zenon blockers: zenon_expired, zenon_near_expiry, zenon_ordering,
	// and participant <2h Bitcoin floor (btc_near_expiry) + missing locktime.
	zExp := zVer
	zExp.ExpirationTime = now - 60
	swZExp := mkPart("bb01000000000041", lockOK, zExp)
	if r, _ := swZExp.BtcFundingBlockerAt(time.Unix(now, 0)); r != "zenon_expired" {
		t.Fatalf("expired Zenon reason = %q, want zenon_expired", r)
	}
	zNear := zVer
	zNear.ExpirationTime = now + 1800
	swZNear := mkPart("bb01000000000042", lockOK, zNear)
	if r, _ := swZNear.BtcFundingBlockerAt(time.Unix(now, 0)); r != "zenon_near_expiry" {
		t.Fatalf("near-expiry Zenon reason = %q, want zenon_near_expiry", r)
	}
	zOrd := zVer
	zOrd.ExpirationTime = lockOK + 3600 // only 1h after lockOK (< 2h MinLegGap)
	swZOrd := mkPart("bb01000000000043", lockOK, zOrd)
	if r, _ := swZOrd.BtcFundingBlockerAt(time.Unix(now, 0)); r != "zenon_ordering" {
		t.Fatalf("ordering-violating Zenon reason = %q, want zenon_ordering", r)
	}
	swPartNearBTC := mkPart("bb01000000000044", now+1800, zVer)
	if r, _ := swPartNearBTC.BtcFundingBlockerAt(time.Unix(now, 0)); r != "btc_near_expiry" {
		t.Fatalf("participant <2h BTC locktime reason = %q, want btc_near_expiry", r)
	}
	swNoLock := mkPart("bb01000000000045", 0, zVer)
	if r, _ := swNoLock.BtcFundingBlockerAt(time.Unix(now, 0)); r != "btc_expired" {
		t.Fatalf("missing locktime reason = %q, want btc_expired", r)
	}
	// Contract script locktime takes precedence over stored LockTime if they disagree.
	swDisagree := mkPart("bb01000000000046", now-600, zVer)
	swDisagree.LockTime = lockOK // stale/edited future LockTime, but contract bytes are expired
	if r, _ := swDisagree.BtcFundingBlockerAt(time.Unix(now, 0)); r != "btc_expired" {
		t.Fatalf("contract-vs-LockTime disagreement trusted LockTime: %q", r)
	}

	// 5. Unfunded participant contract whose Bitcoin LockTime has ALREADY passed:
	// VerifyZenon MUST refuse it cleanly (not pending), whereas once Funding or
	// FundingBroadcast IS set, RejectReason MUST NOT fire (so a participant who
	// already paid can still verify/unlock their ZNN).
	htlcExp = now + 2*3600 + 300
	lockPast := now - 600
	swPast := mkPart("bb01000000000005", lockPast, baseZ)
	if r, _ := swPast.BtcFundingBlockerAt(time.Unix(now, 0)); r != "btc_expired" {
		t.Fatalf("past-locktime BTC reason = %q, want btc_expired", r)
	}
	m := &Manager{Store: a.Store, Chain: &stubBackend{feeRate: 2}, Znn: znn.New(node.URL), Network: "regtest"}
	if _, _, verr := m.VerifyZenon(t.Context(), swPast.ID, htlcID); verr == nil {
		t.Fatal("VerifyZenon accepted a late Zenon HTLC for an unfunded expired Bitcoin contract")
	} else if znn.CheckIncomplete(verr) {
		t.Fatalf("VerifyZenon marked expired-BTC refusal as incomplete/pending: %v", verr)
	}
	// Once Funding (or FundingBroadcast) is set, the same expired Bitcoin
	// contract MUST NOT trigger RejectReason so the participant can still verify/unlock.
	swPastFunded := mkPart("bb0100000000005b", lockPast, baseZ)
	swPastFunded.Funding = &FundingOutput{TxID: strings.Repeat("44", 32), Vout: 0, Value: 400_000, Confirmed: true}
	_ = a.Store.Save(swPastFunded)
	if _, _, verr := m.VerifyZenon(t.Context(), swPastFunded.ID, htlcID); verr != nil {
		t.Fatalf("RejectReason wrongly blocked already-funded expired participant swap: %v", verr)
	}
	swPastBcast := mkPart("bb0100000000005c", lockPast, baseZ)
	swPastBcast.FundingBroadcast = &FundingBroadcast{TxID: strings.Repeat("45", 32)}
	_ = a.Store.Save(swPastBcast)
	if _, _, verr := m.VerifyZenon(t.Context(), swPastBcast.ID, htlcID); verr != nil {
		t.Fatalf("RejectReason wrongly blocked already-broadcast expired participant swap: %v", verr)
	}

	// 5b. Unfunded participant contract whose Bitcoin LockTime is still in the
	// future but < MinLegRemaining (<2h): RejectReason must also refuse it
	// cleanly when unfunded, and allow VerifyZenon once funded.
	htlcExp = now + 4*3600
	lockNearFuture := now + 1800
	swNearFuture := mkPart("bb0100000000005d", lockNearFuture, baseZ)
	if _, _, verr := m.VerifyZenon(t.Context(), swNearFuture.ID, htlcID); verr == nil {
		t.Fatal("VerifyZenon accepted HTLC for unfunded participant contract with <2h BTC locktime")
	} else if znn.CheckIncomplete(verr) {
		t.Fatalf("VerifyZenon marked <2h-BTC refusal as incomplete/pending: %v", verr)
	}
	swNearFutureFunded := mkPart("bb0100000000005e", lockNearFuture, baseZ)
	swNearFutureFunded.Funding = &FundingOutput{TxID: strings.Repeat("46", 32), Vout: 0, Value: 400_000, Confirmed: true}
	_ = a.Store.Save(swNearFutureFunded)
	if _, _, verr := m.VerifyZenon(t.Context(), swNearFutureFunded.ID, htlcID); verr != nil {
		t.Fatalf("RejectReason wrongly blocked already-funded <2h participant swap: %v", verr)
	}

	// 5c. A dust payment (< agreed amount) sent to the contract must NOT clear
	// BtcFundingBlockerAt, so the card continues withholding the address and
	// never invites topping up before the Zenon HTLC is verified.
	swDust := mkPart("bb0100000000005f", lockOK, baseZ)
	swDust.Funding = &FundingOutput{TxID: strings.Repeat("47", 32), Vout: 0, Value: 546, Confirmed: true}
	if r, _ := swDust.BtcFundingBlockerAt(time.Unix(now, 0)); r != "zenon_missing" {
		t.Fatalf("dust-funded swap cleared funding blocker: got %q, want zenon_missing", r)
	}

	// 5d. Post-VerifyZenon BtcFundingBlockerAt gate: contract locktime passes
	// both the initial BtcFundingBlockerAt check and VerifyZenon's RejectReason
	// check, then crosses under 2h during embedded.token.getByZts (after
	// RejectReason was computed) so VerifyZenon itself succeeds and the
	// post-VerifyZenon BtcFundingBlockerAt check in handleBtcFundingCheck is
	// what catches it.
	edgeLock := time.Now().Unix() + int64(MinLegRemaining/time.Second) + 2
	htlcExp = edgeLock + 4*3600
	zEdge := baseZ
	zEdge.HtlcID = htlcID
	zEdge.Verified = true
	zEdge.ExpirationTime = htlcExp
	swPostCheck := mkPart("bb01000000000059", edgeLock, zEdge)
	waitUntilUnix.Store(edgeLock - int64(MinLegRemaining/time.Second) + 1)
	if _, err := checkReq(swPostCheck.ID, node.URL); err == nil ||
		!strings.Contains(err.Error(), "minimum needed") ||
		strings.Contains(err.Error(), "live re-check") {
		t.Fatalf("post-VerifyZenon blocker check did not catch locktime crossing under 2h: %v", err)
	}
	waitUntilUnix.Store(0)

	// 6. Participant with valid locktime and live valid Zenon HTLC -> passes,
	// unless network mismatches, already funded, or already broadcast without AllowResend.
	htlcExp = now + 30*3600
	zGood := baseZ
	zGood.HtlcID = htlcID
	zGood.Verified = true
	zGood.ExpirationTime = htlcExp
	swGood := mkPart("bb01000000000006", lockOK, zGood)
	if r, d := swGood.BtcFundingBlockerAt(time.Unix(now, 0)); r != "" {
		t.Fatalf("valid participant swap blocked: (%q, %q)", r, d)
	}
	if _, err := checkReqOpts(swGood.ID, "mainnet", node.URL, false); err == nil || !strings.Contains(err.Error(), "regtest") {
		t.Fatalf("btcFundingCheck allowed cross-network call: %v", err)
	}
	if _, err := checkReq(swGood.ID, node.URL); err != nil {
		t.Fatalf("btcFundingCheck refused valid participant swap: %v", err)
	}
	// Already broadcast without AllowResend -> refused; with AllowResend -> allowed.
	swGood, err := a.Store.Load(swGood.ID)
	if err != nil {
		t.Fatalf("Load swGood: %v", err)
	}
	swGood.FundingBroadcast = &FundingBroadcast{TxID: strings.Repeat("99", 32)}
	if err := a.Store.Save(swGood); err != nil {
		t.Fatalf("Save swGood FundingBroadcast: %v", err)
	}
	if _, err := checkReqOpts(swGood.ID, "regtest", node.URL, false); err == nil || !strings.Contains(err.Error(), "already broadcast") {
		t.Fatalf("btcFundingCheck allowed duplicate send without AllowResend: %v", err)
	}
	if _, err := checkReqOpts(swGood.ID, "regtest", node.URL, true); err != nil {
		t.Fatalf("btcFundingCheck refused explicit resend: %v", err)
	}
	// Already funded -> refused even with AllowResend.
	swGood, err = a.Store.Load(swGood.ID)
	if err != nil {
		t.Fatalf("Load swGood 2: %v", err)
	}
	swGood.Funding = &FundingOutput{TxID: strings.Repeat("99", 32), Vout: 0, Value: 400_000}
	if err := a.Store.Save(swGood); err != nil {
		t.Fatalf("Save swGood Funding: %v", err)
	}
	if _, err := checkReqOpts(swGood.ID, "regtest", node.URL, true); err == nil || !strings.Contains(err.Error(), "already funded") {
		t.Fatalf("btcFundingCheck allowed funding already-funded swap: %v", err)
	}

	// 7. Initiator sending BTC with valid locktime (>4h) and NO Zenon HTLC ->
	// passes without needing a Zenon node; with <4h remaining -> blocked.
	initKey := mustKey(t)
	initContract, _ := BuildContract(initKey.PKH, peerKey.PKH, now+48*3600, hash)
	swInit := &Swap{
		ID: "bb01000000000007", Network: "regtest", Role: RoleInitiator, Leg: LegSend,
		State: StateAwaitingFunding, Key: initKey, CounterpartyPKH: peerKey.PKH,
		SecretHash: hash, AmountSats: 400_000, DestAddr: regtestDest,
		LockTime: now + 48*3600, Contract: initContract, ContractAddr: "2NinitContract",
	}
	_ = a.Store.Save(swInit)
	if r, d := swInit.BtcFundingBlockerAt(time.Unix(now, 0)); r != "" {
		t.Fatalf("valid initiator send-leg swap blocked: (%q, %q)", r, d)
	}
	if _, err := checkReq(swInit.ID, ""); err != nil {
		t.Fatalf("btcFundingCheck refused valid initiator send-leg swap: %v", err)
	}
	initNearContract, _ := BuildContract(initKey.PKH, peerKey.PKH, now+3*3600, hash)
	swInitNear := *swInit
	swInitNear.ID = "bb01000000000008"
	swInitNear.LockTime = now + 3*3600
	swInitNear.Contract = initNearContract
	_ = a.Store.Save(&swInitNear)
	if r, _ := swInitNear.BtcFundingBlockerAt(time.Unix(now, 0)); r != "btc_near_expiry" {
		t.Fatalf("initiator <4h locktime reason = %q, want btc_near_expiry", r)
	}
	if _, err := checkReq(swInitNear.ID, ""); err == nil {
		t.Fatal("btcFundingCheck allowed funding initiator contract with <4h locktime")
	}

	// 8. Create refuses un-fundably short LockHours on LegSend (<=4h initiator, <=2h participant).
	mCreate := newManager(t, &stubBackend{feeRate: 2})
	if _, err := mCreate.Create(CreateParams{
		Role: RoleInitiator, Leg: LegSend, AmountSats: 100_000, DestAddr: regtestDest, LockHours: 4,
	}); err == nil {
		t.Fatal("Create allowed initiator LegSend with lockHours=4 (unfundable)")
	}
	if _, err := mCreate.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000, DestAddr: regtestDest,
		SecretHashHex: hex.EncodeToString(hash), LockHours: 2,
	}); err == nil {
		t.Fatal("Create allowed participant LegSend with lockHours=2 (unfundable)")
	}
}
