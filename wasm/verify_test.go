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
	err = planUnlock(t.Context(), m, stale, f03Mine, false, plan)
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
	err = planUnlock(t.Context(), m, complete, f03Mine, false, plan)
	if err == nil || !strings.Contains(err.Error(), "does not pass verification now") {
		t.Errorf("an unlock was planned on a stale verified flag: %v", err)
	}
	if plan.Block.Data != "" {
		t.Error("the preimage was packed into the block")
	}
	// And once the entry really pays this user, the unlock is planned.
	paysTo = f03Mine
	plan = &walletBlockPlan{Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, complete, f03Mine, false, plan); err != nil {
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
	if err := planUnlock(t.Context(), m, sw, f03Mine, false, plan); err == nil ||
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

// Once the counterparty has revealed the preimage (participant on LegSend),
// planUnlock must NOT block claiming a live HTLC paying our address over
// pre-commitment time checks (2h MinRemaining, leg ordering) or a stale stored
// verdict, while still refusing expired, wrong-recipient, wrong-hash,
// wrong-id, un-unlockable, or unconfirmed short/wrong-token decoy HTLCs. For
// the initiator (whose unlock is the FIRST publication of the secret), all
// strict checks must remain enforced.
func TestPublicPreimageUnlockAllowsParticipantBeforeExpiryAndKeepsInitiatorStrict(t *testing.T) {
	secret, hash, _ := NewSecret()
	const htlcID = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
	const wrongID = "edededededededededededededededededededededededededededededededed"
	const decoyToken = "zts1qsrxxxxxxxxxxxxxmrhjll"
	now := time.Now().Unix()

	htlcRespID := htlcID
	htlcExp := now + 300 // only 5 minutes left (well under 2h MinRemaining)
	htlcRecipient := f03Mine
	htlcSender := f03Attacker
	htlcHashLock := hash
	htlcHashType := uint8(znn.HashTypeSHA256)
	htlcKeyMaxSize := uint8(32)
	htlcToken := znn.ZnnTokenStandard
	htlcAmount := "1000000000" // 10 ZNN (full agreed amount)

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
			reply(map[string]any{
				"id": htlcRespID, "timeLocked": htlcSender, "hashLocked": htlcRecipient,
				"tokenStandard": htlcToken, "amount": htlcAmount,
				"expirationTime": htlcExp, "hashType": htlcHashType,
				"keyMaxSize": htlcKeyMaxSize,
				"hashLock":   base64.StdEncoding.EncodeToString(htlcHashLock),
			})
		case "ledger.getFrontierMomentum":
			reply(map[string]any{"timestamp": now, "height": 100})
		case "embedded.token.getByZts":
			reply(map[string]any{"tokenStandard": znn.ZnnTokenStandard, "decimals": 8, "symbol": "ZNN"})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(node.Close)

	m := &Manager{Store: NewStore(NewMemStorage()), Znn: znn.New(node.URL), Network: "regtest"}
	myKey, peerKey := mustKey(t), mustKey(t)
	lockFuture := now + 24*3600
	contract, _ := BuildContract(myKey.PKH, peerKey.PKH, lockFuture, hash)

	mkSendSwap := func(role Role, verified bool, amountDisplay string) *Swap {
		return &Swap{
			ID: "cc01000000000001", Network: "regtest", Role: role, Leg: LegSend,
			State: StateRedeemed, Key: myKey, CounterpartyPKH: peerKey.PKH,
			Secret: secret, SecretHash: hash, AmountSats: 400_000,
			LockTime: lockFuture, Contract: contract,
			Zenon: ZenonLeg{
				SelfAddress: f03Mine, PeerAddress: f03Attacker,
				TokenStandard: znn.ZnnTokenStandard, AmountDisplay: amountDisplay,
				HtlcID: htlcID, Verified: verified,
			},
		}
	}

	// 0. Participant with a fully verified, >2h, properly ordered HTLC:
	// builds cleanly with Discrepancy=false so Auto Mode can proceed.
	htlcExp = lockFuture + 4*3600
	partClean := mkSendSwap(RoleParticipant, true, "10")
	plan := &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, partClean, f03Mine, false, plan); err != nil {
		t.Fatalf("clean participant unlock failed: %v", err)
	}
	if plan.Discrepancy {
		t.Fatalf("clean participant unlock unexpectedly set Discrepancy=true: %v", plan.Warnings)
	}

	// 1. Participant with <2h remaining, leg-ordering violation (htlcExp < LockTime+2h),
	// and Verified=false: MUST build a valid unlock block with clean warnings
	// (no "so this is a refusal" text) and Discrepancy=true (so Auto Mode halts).
	htlcExp = now + 300
	part := mkSendSwap(RoleParticipant, false, "10")
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err != nil {
		t.Fatalf("participant public-preimage unlock was refused: %v", err)
	}
	if plan.Block.Data == "" {
		t.Fatal("participant unlock block carried no call data")
	}
	if !plan.Discrepancy {
		t.Fatal("expected Discrepancy=true when pre-commitment checks were waived")
	}
	for _, w := range plan.Warnings {
		if strings.Contains(w, "so this is a refusal") {
			t.Errorf("participant warning echoed refusal wording: %q", w)
		}
	}

	// 2. Participant with short amount or wrong token (decoy HTLC):
	// MUST BE REFUSED by default (allowMismatch=false) so a decoy cannot mark
	// the leg settled while the real HTLC expires, and allowed ONLY when
	// allowMismatch=true (explicit user confirmation).
	htlcAmount = "1" // dust decoy
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil ||
		!strings.Contains(err.Error(), "without explicit confirmation") {
		t.Fatalf("short decoy HTLC was not refused without explicit confirmation: %v", err)
	}
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, true, plan); err != nil {
		t.Fatalf("explicitly confirmed short HTLC was refused: %v", err)
	}
	if !plan.Discrepancy {
		t.Fatal("explicitly confirmed short HTLC must set Discrepancy=true")
	}

	htlcAmount = "1000000000"
	htlcToken = decoyToken
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil ||
		!strings.Contains(err.Error(), "without explicit confirmation") {
		t.Fatalf("wrong-token decoy HTLC was not refused without explicit confirmation: %v", err)
	}
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, true, plan); err != nil {
		t.Fatalf("explicitly confirmed wrong-token HTLC was refused: %v", err)
	}
	htlcToken = znn.ZnnTokenStandard

	// 3. Participant with missing agreed amount and blank SelfAddress:
	// still allowed when preimage is already public, with explicit warnings and Discrepancy=true.
	partMissingTerms := mkSendSwap(RoleParticipant, false, "")
	partMissingTerms.Zenon.SelfAddress = ""
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, partMissingTerms, f03Mine, false, plan); err != nil {
		t.Fatalf("participant unlock with missing terms was refused: %v", err)
	}
	if !plan.Discrepancy {
		t.Fatal("missing-terms participant unlock must set Discrepancy=true")
	}
	sawNoSelfWarn := false
	for _, w := range plan.Warnings {
		if strings.Contains(w, "no Zenon address of your own") {
			sawNoSelfWarn = true
		}
		if strings.Contains(w, "so this is a refusal") {
			t.Errorf("missing-terms warning echoed refusal wording: %q", w)
		}
	}
	if !sawNoSelfWarn {
		t.Fatalf("expected blank SelfAddress warning, got %v", plan.Warnings)
	}

	// 4. Initiator (unlock IS first publication of secret): EVERY strict gate
	// MUST hold independently (Verified, MissingZenonTerms, <2h MinRemaining,
	// leg ordering).
	// 4a. Live HTLC passes Verify, but stored Verified=false -> refused.
	htlcExp = lockFuture - 3*3600 // valid participant Zenon expiry before initiator's BTC locktime
	initUnverified := mkSendSwap(RoleInitiator, false, "10")
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, initUnverified, f03Mine, false, plan); err == nil ||
		!strings.Contains(err.Error(), "has not passed verification") {
		t.Fatalf("initiator unlock with Verified=false was not refused: %v", err)
	}
	// 4b. Stored Verified=true, but MissingZenonTerms (blank amount) -> refused.
	initMissing := mkSendSwap(RoleInitiator, true, "")
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, initMissing, f03Mine, false, plan); err == nil ||
		!strings.Contains(err.Error(), "not unlocking") {
		t.Fatalf("initiator unlock with missing terms was not refused: %v", err)
	}
	// 4c. Stored Verified=true, ordering valid, but <2h remaining -> refused.
	htlcExp = now + 300
	initSw := mkSendSwap(RoleInitiator, true, "10")
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, initSw, f03Mine, false, plan); err == nil ||
		!strings.Contains(err.Error(), "expires in") {
		t.Fatalf("initiator unlock with 5m left was not refused on MinRemaining: %v", err)
	}
	if plan.Block.Data != "" {
		t.Fatal("initiator refusal still packed preimage into block data")
	}
	// 4d. Stored Verified=true, >2h left, but expires AFTER initiator's BTC locktime (ordering violation) -> refused.
	htlcExp = lockFuture + 3*3600
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, initSw, f03Mine, false, plan); err == nil ||
		!strings.Contains(err.Error(), "later than") {
		t.Fatalf("initiator unlock breaking leg ordering was not refused: %v", err)
	}

	// 5. Participant unlock exact expiry boundary and mandatory validity checks.
	// 5a. Exact expiry boundary: ExpirationTime == now is refused; now + 1 is allowed.
	htlcExp = now
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("HTLC expiring at exactly now was not refused for participant: %v", err)
	}
	htlcExp = now + 1
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err != nil {
		t.Fatalf("HTLC with 1s left was refused for participant: %v", err)
	}

	// 5b. Node returns a different HTLC ID -> refused.
	htlcExp = now + 300
	htlcRespID = wrongID
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil || !strings.Contains(err.Error(), "answered with HTLC") {
		t.Fatalf("mismatched HTLC ID from node was not refused for participant: %v", err)
	}
	htlcRespID = htlcID

	// 5c. Stored SecretHash mismatches Secret -> refused.
	badHashPart := mkSendSwap(RoleParticipant, false, "10")
	badHashPart.SecretHash = bytes.Repeat([]byte{0x99}, 32)
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, badHashPart, f03Mine, false, plan); err == nil || !strings.Contains(err.Error(), "secret hash") {
		t.Fatalf("mismatched SecretHash was not refused for participant: %v", err)
	}

	// 5d. Wrong recipient, wrong hashlock, wrong hashType, too-small keyMaxSize -> all refused.
	htlcRecipient = f03Attacker
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil || !strings.Contains(err.Error(), "not your address") {
		t.Fatalf("wrong-recipient HTLC was not refused for participant: %v", err)
	}

	htlcRecipient = f03Mine
	htlcHashLock = bytes.Repeat([]byte{0xee}, 32)
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil || !strings.Contains(err.Error(), "hashlock") {
		t.Fatalf("wrong-hashlock HTLC was not refused for participant: %v", err)
	}

	htlcHashLock = hash
	htlcHashType = 0
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil || !strings.Contains(err.Error(), "hashType") {
		t.Fatalf("wrong-hashType HTLC was not refused for participant: %v", err)
	}

	htlcHashType = znn.HashTypeSHA256
	htlcKeyMaxSize = 16
	plan = &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, part, f03Mine, false, plan); err == nil || !strings.Contains(err.Error(), "keyMaxSize") {
		t.Fatalf("too-small keyMaxSize HTLC was not refused for participant: %v", err)
	}
}

// Regression test for the decoy-HTLC redirect attack: once the real HTLC has
// passed verification, a peer sending a dust decoy HTLC with the same hashlock
// must NOT overwrite sw.Zenon.HtlcID — even if re-verifying the real HTLC with
// under 2 hours left has cleared Verified, and even on a pre-upgrade record
// loaded without VerifiedHtlcID populated.
func TestDecoyHtlcCannotOverwritePreviouslyVerifiedHtlc(t *testing.T) {
	secret, hash, _ := NewSecret()
	const realID = "1111111111111111111111111111111111111111111111111111111111111111"
	const decoyID = "2222222222222222222222222222222222222222222222222222222222222222"
	now := time.Now().Unix()
	lockFuture := now + 24*3600
	realExp := lockFuture + 4*3600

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
		switch req.Method {
		case "embedded.htlc.getById":
			var id string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &id)
			}
			if id == realID {
				reply(map[string]any{
					"id": realID, "timeLocked": f03Attacker, "hashLocked": f03Mine,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": realExp, "hashType": znn.HashTypeSHA256,
					"keyMaxSize": 32, "hashLock": base64.StdEncoding.EncodeToString(hash),
				})
				return
			}
			// Decoy HTLC: same hashlock and payee, 1 base unit.
			reply(map[string]any{
				"id": decoyID, "timeLocked": f03Attacker, "hashLocked": f03Mine,
				"tokenStandard": znn.ZnnTokenStandard, "amount": "1",
				"expirationTime": realExp, "hashType": znn.HashTypeSHA256,
				"keyMaxSize": 32, "hashLock": base64.StdEncoding.EncodeToString(hash),
			})
		case "ledger.getFrontierMomentum":
			reply(map[string]any{"timestamp": now, "height": 100})
		case "embedded.token.getByZts":
			reply(map[string]any{"tokenStandard": znn.ZnnTokenStandard, "decimals": 8, "symbol": "ZNN"})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(node.Close)

	store := NewStore(NewMemStorage())
	m := &Manager{Store: store, Znn: znn.New(node.URL), Network: "regtest"}
	myKey, peerKey := mustKey(t), mustKey(t)
	contract, _ := BuildContract(myKey.PKH, peerKey.PKH, lockFuture, hash)

	sw := &Swap{
		ID: "deca000000000001", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateFunded, Key: myKey, CounterpartyPKH: peerKey.PKH,
		Secret: secret, SecretHash: hash, AmountSats: 400_000,
		LockTime: lockFuture, Contract: contract,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
		},
	}
	if err := store.Save(sw); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// 1. Verify the real HTLC -> passes, records VerifiedHtlcID.
	got, _, err := m.VerifyZenon(t.Context(), sw.ID, realID)
	if err != nil || !got.Zenon.Verified || got.Zenon.VerifiedHtlcID != realID {
		t.Fatalf("real HTLC did not verify cleanly: err=%v verified=%v verifiedId=%q",
			err, got.Zenon.Verified, got.Zenon.VerifiedHtlcID)
	}

	// 2. Attacker sends decoy HTLC while real one is verified -> MUST NOT overwrite.
	got, _, err = m.VerifyZenon(t.Context(), sw.ID, decoyID)
	if err == nil {
		t.Fatal("decoy HTLC unexpectedly passed verification")
	}
	if got.Zenon.HtlcID != realID || !got.Zenon.Verified {
		t.Fatalf("decoy overwrote verified HTLC: id=%q verified=%v", got.Zenon.HtlcID, got.Zenon.Verified)
	}

	// 3. Time advances so the real HTLC has <2h left; re-verifying realID clears Verified,
	// but VerifiedHtlcID must remain realID so a subsequent decoy STILL cannot replace it.
	realExp = now + 300
	got, _, err = m.VerifyZenon(t.Context(), sw.ID, realID)
	if err == nil || got.Zenon.Verified {
		t.Fatalf("re-verifying realID with 5m left should clear Verified: err=%v verified=%v", err, got.Zenon.Verified)
	}
	if got.Zenon.VerifiedHtlcID != realID {
		t.Fatalf("VerifiedHtlcID was lost on <2h re-verify: got %q", got.Zenon.VerifiedHtlcID)
	}
	got, _, err = m.VerifyZenon(t.Context(), sw.ID, decoyID)
	if err == nil {
		t.Fatal("decoy HTLC unexpectedly passed verification after <2h re-verify")
	}
	if got.Zenon.HtlcID != realID {
		t.Fatalf("decoy overwrote real HTLC after <2h cleared Verified: got %q", got.Zenon.HtlcID)
	}

	// 4. Pre-upgrade record loaded with Verified=true and VerifiedHtlcID="" gets backfilled on Load.
	legacy := &Swap{
		ID: "deca000000000002", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateFunded, Key: myKey, CounterpartyPKH: peerKey.PKH,
		Secret: secret, SecretHash: hash, AmountSats: 400_000,
		LockTime: lockFuture, Contract: contract,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HtlcID: realID, Verified: true, // VerifiedHtlcID intentionally omitted
		},
	}
	if err := store.Save(legacy); err != nil {
		t.Fatalf("Save legacy: %v", err)
	}
	loaded, err := store.Load(legacy.ID)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if loaded.Zenon.VerifiedHtlcID != realID {
		t.Fatalf("expected VerifiedHtlcID backfill on Load, got %q", loaded.Zenon.VerifiedHtlcID)
	}
	got, _, _ = m.VerifyZenon(t.Context(), legacy.ID, decoyID)
	if got.Zenon.HtlcID != realID {
		t.Fatalf("decoy overwrote pre-upgrade verified HTLC: got %q", got.Zenon.HtlcID)
	}
}
