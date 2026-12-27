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
				reply(map[string]any{"height": 30000, "timestamp": time.Now().Unix(), "chainIdentifier": 69})
			case "ledger.getMomentumsByHeight":
				reply(map[string]any{"list": []map[string]any{{"height": 1, "hash": strings.Repeat("11", 32), "timestamp": 1, "chainIdentifier": 69}}})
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
			reply(map[string]any{"height": 30000, "timestamp": time.Now().Unix(), "chainIdentifier": 69})
		case "ledger.getMomentumsByHeight":
			reply(map[string]any{"list": []map[string]any{{"height": 1, "hash": strings.Repeat("11", 32), "timestamp": 1, "chainIdentifier": 69}}})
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
		Contract: []byte{0x01},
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
		Contract: []byte{0x01},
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

// Covers the three verification-integrity guarantees:
//  1. F-340fedf50c: verifying a counterparty HTLC before the Bitcoin contract
//     exists cannot succeed (stays pending because ordering cannot run), and
//     SetCounterpartyPKH clears any pre-existing Verified verdict when the
//     contract is built; load also withdraws pre-upgrade pre-contract verdicts.
//  2. F-052bcd50be: peer-supplied HTLC ids are refused when ZenonHtlcIsOurs,
//     failing candidates cannot overwrite a verified/previously-verified/own
//     HTLC id, and committed verified HTLCs cannot be replaced by peers.
//  3. X-c626ec7f66: VerifyZenon, FindZenonHtlc, and Refresh refuse when
//     sw.Network != m.Network, and switching the Zenon node to a different
//     chain (chainIdentifier or genesis hash) withdraws Verified on Refresh
//     and blocks planUnlock.
func TestZenonVerificationIntegrity(t *testing.T) {
	secret, hash, _ := NewSecret()
	const (
		goodID  = "1010101010101010101010101010101010101010101010101010101010101010"
		decoyID = "2020202020202020202020202020202020202020202020202020202020202020"
		altID   = "3030303030303030303030303030303030303030303030303030303030303030"
	)
	now := time.Now().Unix()

	chainID := uint64(1)
	genesisHash := strings.Repeat("aa", 32)
	goodExp := now + 30*3600
	goodAmt := "1000000000"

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
			switch id {
			case goodID:
				reply(map[string]any{
					"id": goodID, "timeLocked": f03Attacker, "hashLocked": f03Mine,
					"tokenStandard": znn.ZnnTokenStandard, "amount": goodAmt,
					"expirationTime": goodExp, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash),
				})
			case decoyID:
				// Decoy with same hashlock & payee, but 1 base unit (fails amount check).
				reply(map[string]any{
					"id": decoyID, "timeLocked": f03Attacker, "hashLocked": f03Mine,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1",
					"expirationTime": goodExp, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash),
				})
			case altID:
				// Valid second HTLC to test committed peer replacement refusal.
				reply(map[string]any{
					"id": altID, "timeLocked": f03Attacker, "hashLocked": f03Mine,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": goodExp, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash),
				})
			default:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32000, "message": "data non existent"},
				})
			}
		case "ledger.getFrontierMomentum":
			reply(map[string]any{"timestamp": now, "height": 100, "hash": strings.Repeat("ff", 32), "chainIdentifier": chainID})
		case "ledger.getMomentumsByHeight":
			reply(map[string]any{"list": []map[string]any{{"height": 1, "hash": genesisHash, "timestamp": now - 1000, "chainIdentifier": chainID}}})
		case "embedded.token.getByZts":
			reply(map[string]any{"tokenStandard": znn.ZnnTokenStandard, "decimals": 8, "symbol": "ZNN"})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(node.Close)

	m := newManager(t, &stubBackend{feeRate: 2})
	m.Znn = znn.New(node.URL)

	// 1a. F-340fedf50c: participant send-leg swap WITHOUT counterparty PKH (no
	// contract yet): verifying a short-expiry HTLC (now+3h < LockTime+2h) MUST
	// fail as incomplete/pending (Verified=false, VerifyPending=true).
	goodExp = now + 3*3600
	sw, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegSend, AmountSats: 100_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(hash),
		ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, _, verr := m.VerifyZenonFromPeer(t.Context(), sw.ID, goodID)
	if verr == nil || !znn.CheckIncomplete(verr) {
		t.Fatalf("pre-contract VerifyZenon err = %v, want incomplete check", verr)
	}
	if got.Zenon.Verified || !got.Zenon.VerifyPending {
		t.Fatalf("pre-contract state: verified=%v pending=%v, want false/true",
			got.Zenon.Verified, got.Zenon.VerifyPending)
	}

	// 1b. Pre-upgrade swap that somehow persisted Verified=true with no Contract:
	// Store.Load must withdraw Verified immediately, and SetCounterpartyPKH must
	// also clear Verified & mark VerifyPending=true when building the contract.
	preUpgrade := &Swap{
		ID: "dd01000000000001", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateAwaitingFunding, Key: mustKey(t), SecretHash: hash,
		AmountSats: 100_000, DestAddr: regtestDest, LockTime: now + 24*3600,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker, AmountDisplay: "10",
			TokenStandard: znn.ZnnTokenStandard, HtlcID: goodID, Verified: true,
		},
	}
	if err := m.Store.Save(preUpgrade); err != nil {
		t.Fatalf("Save preUpgrade: %v", err)
	}
	loadedPre, _ := m.Store.Load(preUpgrade.ID)
	if loadedPre.Zenon.Verified || !loadedPre.Zenon.VerifyPending {
		t.Fatalf("Load did not withdraw pre-contract Verified: verified=%v pending=%v",
			loadedPre.Zenon.Verified, loadedPre.Zenon.VerifyPending)
	}
	peerKey := mustKey(t)
	built, err := m.SetCounterpartyPKH(sw.ID, hex.EncodeToString(peerKey.PKH))
	if err != nil {
		t.Fatalf("SetCounterpartyPKH: %v", err)
	}
	if built.Zenon.Verified || !built.Zenon.VerifyPending {
		t.Fatalf("SetCounterpartyPKH left bad verdict state: verified=%v pending=%v",
			built.Zenon.Verified, built.Zenon.VerifyPending)
	}
	// Now re-verifying the short-expiry HTLC fails HARD on leg ordering!
	if _, _, verr := m.VerifyZenon(t.Context(), sw.ID, goodID); verr == nil || znn.CheckIncomplete(verr) {
		t.Fatalf("post-contract VerifyZenon of short-expiry HTLC = %v, want hard ordering refusal", verr)
	}

	// 2. F-052bcd50be: once goodID passes full verification (with chain identity
	// recorded), a failing decoy id from the peer CANNOT overwrite HtlcID, even
	// after goodID later falls under 2h remaining and loses Verified! And once
	// funded, even a different valid altID from the peer is refused.
	goodExp = now + 30*3600
	verSw, _, verr := m.VerifyZenon(t.Context(), sw.ID, goodID)
	if verr != nil || !verSw.Zenon.Verified || verSw.Zenon.VerifiedChainID != 1 || verSw.Zenon.VerifiedAnchorHash != genesisHash {
		t.Fatalf("VerifyZenon valid HTLC: sw=%+v err=%v", verSw, verr)
	}
	if _, _, verr := m.VerifyZenonFromPeer(t.Context(), sw.ID, decoyID); verr == nil {
		t.Fatal("VerifyZenonFromPeer accepted failing decoyID over verified goodID")
	}
	afterDecoy, _ := m.Store.Load(sw.ID)
	if afterDecoy.Zenon.HtlcID != goodID || !afterDecoy.Zenon.Verified {
		t.Fatalf("failing decoyID clobbered verified swap: %+v", afterDecoy.Zenon)
	}
	// Even if goodID drops under 2h and a re-check clears Verified, VerifiedHtlcID
	// still blocks decoyID from overwriting goodID.
	goodExp = now + 1800
	_, _, _ = m.VerifyZenon(t.Context(), sw.ID, goodID)
	if _, _, verr := m.VerifyZenonFromPeer(t.Context(), sw.ID, decoyID); verr == nil {
		t.Fatal("VerifyZenonFromPeer accepted decoyID after Verified cleared on goodID")
	}
	afterDecoy2, _ := m.Store.Load(sw.ID)
	if afterDecoy2.Zenon.HtlcID != goodID {
		t.Fatalf("decoyID overwrote previously-verified goodID: got %q", afterDecoy2.Zenon.HtlcID)
	}
	// Restore goodExp, verify, mark funded, and ensure peer cannot swap to altID.
	goodExp = now + 30*3600
	verSw, _, verr = m.VerifyZenon(t.Context(), sw.ID, goodID)
	if verr != nil || !verSw.Zenon.Verified {
		t.Fatalf("re-verify goodID: err=%v", verr)
	}
	verSw.Funding = &FundingOutput{TxID: strings.Repeat("55", 32), Vout: 0, Value: 100_000, Confirmed: true}
	verSw.Secret = secret
	if err := m.Store.Save(verSw); err != nil {
		t.Fatalf("Save funded: %v", err)
	}
	if _, _, verr := m.VerifyZenonFromPeer(t.Context(), sw.ID, altID); verr == nil {
		t.Fatal("VerifyZenonFromPeer replaced committed verified HTLC with altID")
	}
	// Peer-supplied HTLC id on our own leg (ZenonHtlcIsOurs) must be refused outright.
	ownLeg, _ := m.Create(CreateParams{
		Role: RoleInitiator, Leg: LegReceive, AmountSats: 100_000,
		DestAddr: regtestDest, ZenonSelfAddress: f03Mine, ZenonPeerAddress: f03Attacker, ZenonAmount: "10",
	})
	if _, _, verr := m.VerifyZenonFromPeer(t.Context(), ownLeg.ID, decoyID); verr == nil ||
		!strings.Contains(verr.Error(), "you create the Zenon HTLC") {
		t.Fatalf("VerifyZenonFromPeer on own leg = %v, want own-leg refusal", verr)
	}

	// 3. X-c626ec7f66: cross-network VerifyZenon, FindZenonHtlc, and Refresh are
	// refused when m.Network != sw.Network; and switching the Zenon node to a
	// different chain (chainIdentifier or genesis hash) blocks planUnlock and
	// causes Refresh to withdraw Verified.
	wrongNetMgr := &Manager{Store: m.Store, Chain: &stubBackend{feeRate: 2}, Znn: m.Znn, Network: "mainnet"}
	if _, _, err := wrongNetMgr.VerifyZenon(t.Context(), sw.ID, goodID); err == nil || !strings.Contains(err.Error(), "switch network") {
		t.Fatalf("cross-network VerifyZenon = %v, want switch network refusal", err)
	}
	if _, _, err := wrongNetMgr.FindZenonHtlc(t.Context(), sw.ID); err == nil || !strings.Contains(err.Error(), "switch network") {
		t.Fatalf("cross-network FindZenonHtlc = %v, want switch network refusal", err)
	}
	if _, err := wrongNetMgr.Refresh(t.Context(), sw.ID); err == nil || !strings.Contains(err.Error(), "switch network") {
		t.Fatalf("cross-network Refresh = %v, want switch network refusal", err)
	}

	// Switch the Zenon node to chain 69 (same Network="regtest", different Zenon chain):
	// planUnlock must refuse, and Refresh must withdraw Verified!
	chainID = 69
	plan := &walletBlockPlan{Action: "unlock", Block: newWalletBlock(69, f03Mine)}
	if err := planUnlock(t.Context(), m, verSw, f03Mine, plan); err == nil || !strings.Contains(err.Error(), "chain 1") {
		t.Fatalf("planUnlock allowed unlocking after Zenon node switched chain: %v", err)
	}
	refreshed, err := m.Refresh(t.Context(), sw.ID)
	if err != nil {
		t.Fatalf("Refresh after Zenon chain switch: %v", err)
	}
	if refreshed.Zenon.Verified || !refreshed.Zenon.VerifyPending {
		t.Fatalf("Refresh did not withdraw Verified after Zenon chain switch: verified=%v pending=%v",
			refreshed.Zenon.Verified, refreshed.Zenon.VerifyPending)
	}

	// Also verify genesis-hash mismatch when ChainIdentifier is identical (e.g. two devnets both chain 69).
	chainID = 69
	genesisHash = strings.Repeat("bb", 32)
	verSw2, _, verr := m.VerifyZenon(t.Context(), sw.ID, goodID)
	if verr != nil || !verSw2.Zenon.Verified || verSw2.Zenon.VerifiedAnchorHash != strings.Repeat("bb", 32) {
		t.Fatalf("VerifyZenon on devnet A: sw=%+v err=%v", verSw2, verr)
	}
	genesisHash = strings.Repeat("cc", 32) // switched to devnet B, still chain 69!
	refreshed2, err := m.Refresh(t.Context(), sw.ID)
	if err != nil {
		t.Fatalf("Refresh after devnet genesis switch: %v", err)
	}
	if refreshed2.Zenon.Verified {
		t.Fatal("Refresh did not withdraw Verified when genesis momentum hash changed on same chainIdentifier")
	}
}

// Covers the round-1 review findings and mutation-test gaps for PR 7:
//   - Must-fix 1: user can manually replace a wrong unverified HtlcID on their
//     own leg with the real expired HTLC id so planReclaim works.
//   - Must-fix 2: Refresh does NOT withdraw Verified on an already-unlocked
//     leg (UnlockHash or UnlockSeen) when the Zenon node switches chain.
//   - Must-fix 3: pre-upgrade Verified=true records backfill VerifiedHtlcID on
//     Load and mark missing-chain verdicts VerifyPending=true (except unlocked).
//   - Should-fix 4: FrontierMomentum / MomentumAt failure leaves VerifyPending=true
//     instead of silently storing Verified=true with no chain identity.
//   - Should-fix 5: mainnet (and empty-network) swaps refuse non-mainnet Zenon
//     chain identifiers (e.g. 69 or 73404), and testnet3 == testnet.
//   - Mutation gaps: handleZenon fromPeer routing, fate.Existed non-overwrite,
//     UnlockHash/UnlockSeen overwrite protection, SetCounterpartyPKH direct
//     reset of Verified, and both Zenon-initiating exemptions.
func TestZenonVerificationIntegrityEdgeCases(t *testing.T) {
	secret, hash, _ := NewSecret()
	const (
		goodID    = "4040404040404040404040404040404040404040404040404040404040404040"
		wrongID   = "5050505050505050505050505050505050505050505050505050505050505050"
		expiredID = "6060606060606060606060606060606060606060606060606060606060606060"
		goneID    = "7070707070707070707070707070707070707070707070707070707070707070"
	)
	now := time.Now().Unix()

	chainID := uint64(69)
	genesisHash := strings.Repeat("dd", 32)
	failFrontier := false
	failGenesis := false
	unlockData, _ := znn.PackUnlock(bytes.Repeat([]byte{0x70}, 32), secret)
	unlockBlockHash := strings.Repeat("88", 32)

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
			switch id {
			case goodID:
				reply(map[string]any{
					"id": goodID, "timeLocked": f03Mine, "hashLocked": f03Attacker,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": now + 30*3600, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash),
				})
			case expiredID:
				// User's own expired HTLC that needs manual paste so planReclaim can reclaim it.
				reply(map[string]any{
					"id": expiredID, "timeLocked": f03Mine, "hashLocked": f03Attacker,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1000000000",
					"expirationTime": now - 60, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash),
				})
			case wrongID:
				reply(map[string]any{
					"id": wrongID, "timeLocked": f03Attacker, "hashLocked": f03Mine,
					"tokenStandard": znn.ZnnTokenStandard, "amount": "1",
					"expirationTime": now + 30*3600, "hashType": 1, "keyMaxSize": 32,
					"hashLock": base64.StdEncoding.EncodeToString(hash),
				})
			default:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32000, "message": "data non existent"},
				})
			}
		case "ledger.getFrontierMomentum":
			if failFrontier {
				http.Error(w, "frontier down", http.StatusServiceUnavailable)
				return
			}
			reply(map[string]any{"timestamp": now, "height": 100, "hash": strings.Repeat("ee", 32), "chainIdentifier": chainID})
		case "ledger.getMomentumsByHeight":
			if failGenesis {
				http.Error(w, "genesis down", http.StatusServiceUnavailable)
				return
			}
			reply(map[string]any{"list": []map[string]any{{"height": 1, "hash": genesisHash, "timestamp": now - 1000, "chainIdentifier": chainID}}})
		case "embedded.token.getByZts":
			reply(map[string]any{"tokenStandard": znn.ZnnTokenStandard, "decimals": 8, "symbol": "ZNN"})
		case "ledger.getAccountBlockByHash":
			var h string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &h)
			}
			if h == goneID {
				reply(map[string]any{"hash": goneID, "toAddress": znn.HtlcContractAddress, "address": f03Mine})
				return
			}
			if h == unlockBlockHash {
				reply(map[string]any{
					"hash": unlockBlockHash, "toAddress": znn.HtlcContractAddress,
					"address": f03Attacker, "data": base64.StdEncoding.EncodeToString(unlockData),
				})
				return
			}
			reply(nil)
		case "ledger.getAccountBlocksByPage":
			reply(map[string]any{
				"count": 1, "more": false,
				"list": []map[string]any{{
					"hash": unlockBlockHash, "toAddress": znn.HtlcContractAddress,
					"address": f03Attacker, "data": base64.StdEncoding.EncodeToString(unlockData),
				}},
			})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(node.Close)

	store := NewStore(NewMemStorage())
	m := &Manager{Store: store, Chain: &stubBackend{feeRate: 2}, Znn: znn.New(node.URL), Network: "regtest"}
	api := &API{Store: store}
	myKey, peerKey := mustKey(t), mustKey(t)
	lockFuture := now + 24*3600
	contract, _ := BuildContract(myKey.PKH, peerKey.PKH, lockFuture, hash)

	// 1. Must-fix 1 + handleZenon fromPeer routing:
	// On our own leg (ZenonHtlcIsOurs), handleZenon with fromPeer=true refuses
	// peer-sent ids, whereas manual VerifyZenon (fromPeer=false) allows
	// replacing a wrong unverified HtlcID with our real expired HTLC id so
	// planReclaim can reclaim it.
	ownSw := &Swap{
		ID: "ee01000000000001", Network: "regtest", Role: RoleInitiator, Leg: LegReceive,
		State: StateAwaitingFunding, Key: myKey, Secret: secret, SecretHash: hash,
		AmountSats: 100_000, DestAddr: regtestDest, LockTime: lockFuture,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HtlcID: wrongID, Verified: false,
		},
	}
	if err := store.Save(ownSw); err != nil {
		t.Fatalf("Save ownSw: %v", err)
	}
	peerBody, _ := json.Marshal(map[string]any{
		"id": ownSw.ID, "htlcId": expiredID, "fromPeer": true,
		"settings": map[string]any{"network": "regtest", "znnUrl": node.URL},
	})
	if _, err := handleZenon(t.Context(), api, peerBody); err == nil || !strings.Contains(err.Error(), "you create the Zenon HTLC") {
		t.Fatalf("handleZenon(fromPeer=true) on own leg = %v, want own-leg refusal", err)
	}
	manualBody, _ := json.Marshal(map[string]any{
		"id": ownSw.ID, "htlcId": expiredID, "fromPeer": false,
		"settings": map[string]any{"network": "regtest", "znnUrl": node.URL},
	})
	if _, err := handleZenon(t.Context(), api, manualBody); err != nil {
		t.Fatalf("handleZenon(fromPeer=false) manual own-leg expired HTLC paste failed: %v", err)
	}
	reloadedOwn, _ := store.Load(ownSw.ID)
	if reloadedOwn.Zenon.HtlcID != expiredID {
		t.Fatalf("manual own-leg paste did not replace wrong unverified id: got %q, want %q",
			reloadedOwn.Zenon.HtlcID, expiredID)
	}
	reclaimPlan := &walletBlockPlan{Action: "reclaim", Block: newWalletBlock(69, f03Mine)}
	if err := planReclaim(t.Context(), m, reloadedOwn, f03Mine, &znn.Momentum{Timestamp: now}, reclaimPlan); err != nil {
		t.Fatalf("planReclaim on manually corrected expired HTLC failed: %v", err)
	}

	// 2. Both Zenon-initiating exemptions (RoleInitiator + LegReceive):
	// VerifyZenon BEFORE contract exists succeeds (no OrderingUncheckable) AND
	// Store.Load keeps Verified=true without a contract.
	initZnn := &Swap{
		ID: "ee01000000000002", Network: "regtest", Role: RoleInitiator, Leg: LegReceive,
		State: StateAwaitingFunding, Key: myKey, Secret: secret, SecretHash: hash,
		AmountSats: 100_000, DestAddr: regtestDest,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
		},
	}
	if err := store.Save(initZnn); err != nil {
		t.Fatalf("Save initZnn: %v", err)
	}
	gotInitZnn, _, verr := m.VerifyZenon(t.Context(), initZnn.ID, goodID)
	if verr != nil || !gotInitZnn.Zenon.Verified {
		t.Fatalf("Zenon-initiating VerifyZenon before contract failed: sw=%+v err=%v", gotInitZnn, verr)
	}
	loadedInitZnn, _ := store.Load(initZnn.ID)
	if !loadedInitZnn.Zenon.Verified {
		t.Fatal("Store.Load wrongly withdrew Verified on Zenon-initiating swap before contract existed")
	}

	// 3. Must-fix 2 + UnlockHash/UnlockSeen overwrite protection:
	// Once UnlockHash or UnlockSeen is set, Refresh does NOT withdraw Verified
	// on a Zenon chain switch, and a failing candidate cannot overwrite HtlcID.
	unlockedSw := &Swap{
		ID: "ee01000000000003", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateRedeemed, Key: myKey, CounterpartyPKH: peerKey.PKH,
		Secret: secret, SecretHash: hash, AmountSats: 100_000, DestAddr: regtestDest,
		LockTime: lockFuture, Contract: contract, ContractAddr: "2NtestUnlocked",
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HtlcID: goodID, Verified: true, VerifiedChainID: 1,
			VerifiedAnchorHeight: 1, VerifiedAnchorHash: strings.Repeat("aa", 32),
			UnlockHash: strings.Repeat("99", 32),
		},
	}
	if err := store.Save(unlockedSw); err != nil {
		t.Fatalf("Save unlockedSw: %v", err)
	}
	// Node is on chain 69 while unlockedSw verified on chain 1 -> Refresh MUST keep Verified=true!
	refUnlocked, err := m.Refresh(t.Context(), unlockedSw.ID)
	if err != nil {
		t.Fatalf("Refresh unlockedSw: %v", err)
	}
	if !refUnlocked.Zenon.Verified {
		t.Fatal("Refresh withdrew Verified on an already-unlocked leg when Zenon node switched chain")
	}
	// Even with Verified=false and VerifiedHtlcID="", UnlockHash/UnlockSeen
	// alone must prevent a failing candidate from overwriting HtlcID.
	unlockedSw, _ = store.Load(unlockedSw.ID)
	unlockedSw.Zenon.Verified = false
	unlockedSw.Zenon.VerifiedHtlcID = ""
	if err := store.Save(unlockedSw); err != nil {
		t.Fatalf("Save unlockedSw 2: %v", err)
	}
	if _, _, verr := m.VerifyZenon(t.Context(), unlockedSw.ID, wrongID); verr == nil {
		t.Fatal("failing wrongID accepted over UnlockHash leg")
	}
	checkUnl, _ := store.Load(unlockedSw.ID)
	if checkUnl.Zenon.HtlcID != goodID {
		t.Fatalf("failing wrongID overwrote HtlcID despite UnlockHash: got %q", checkUnl.Zenon.HtlcID)
	}

	// 4. fate.Existed non-overwrite guard: when HtlcID is already set on a
	// SecretArrivesOnZenon swap, recovering a preimage via goneID must save
	// Secret and UnlockSeen WITHOUT replacing the existing HtlcID.
	fateSw := &Swap{
		ID: "ee01000000000004", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateFunded, Key: myKey, SecretHash: hash, AmountSats: 100_000,
		DestAddr: regtestDest, LockTime: lockFuture, Contract: contract,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HtlcID: goodID,
		},
	}
	if err := store.Save(fateSw); err != nil {
		t.Fatalf("Save fateSw: %v", err)
	}
	gotFate, _, _ := m.VerifyZenon(t.Context(), fateSw.ID, goneID)
	if gotFate == nil || !bytes.Equal(gotFate.Secret, secret) || !gotFate.Zenon.UnlockSeen {
		t.Fatalf("fate.Existed did not recover preimage: %+v", gotFate)
	}
	if gotFate.Zenon.HtlcID != goodID {
		t.Fatalf("fate.Existed overwrote existing HtlcID %q with %q", goodID, gotFate.Zenon.HtlcID)
	}

	// 5. Must-fix 3: pre-upgrade Verified=true record (no VerifiedHtlcID, no
	// VerifiedChainID/AnchorHash) backfills VerifiedHtlcID AND withdraws Verified
	// to VerifyPending=true on Load (unless unlocked), and a decoy still cannot
	// overwrite HtlcID!
	legacy := &Swap{
		ID: "ee01000000000005", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateFunded, Key: myKey, CounterpartyPKH: peerKey.PKH,
		SecretHash: hash, AmountSats: 100_000, DestAddr: regtestDest,
		LockTime: lockFuture, Contract: contract,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HtlcID: goodID, Verified: true,
		},
	}
	if err := store.Save(legacy); err != nil {
		t.Fatalf("Save legacy: %v", err)
	}
	loadedLegacy, _ := store.Load(legacy.ID)
	if loadedLegacy.Zenon.VerifiedHtlcID != goodID {
		t.Fatalf("pre-upgrade Load did not backfill VerifiedHtlcID: got %q", loadedLegacy.Zenon.VerifiedHtlcID)
	}
	if loadedLegacy.Zenon.Verified || !loadedLegacy.Zenon.VerifyPending {
		t.Fatalf("pre-upgrade missing-chain verdict: verified=%v pending=%v, want false/true",
			loadedLegacy.Zenon.Verified, loadedLegacy.Zenon.VerifyPending)
	}
	if _, _, verr := m.VerifyZenonFromPeer(t.Context(), legacy.ID, wrongID); verr == nil {
		t.Fatal("decoy accepted on backfilled pre-upgrade swap")
	}
	afterLegacyDecoy, _ := store.Load(legacy.ID)
	if afterLegacyDecoy.Zenon.HtlcID != goodID {
		t.Fatalf("decoy overwrote backfilled pre-upgrade HtlcID: got %q", afterLegacyDecoy.Zenon.HtlcID)
	}

	// 6. SetCounterpartyPKH clears Verified directly even when the swap had a
	// contractless Verified state (using a Zenon-initiating shape or direct
	// SetCounterpartyPKH on a send swap with HtlcID).
	pkhSw := &Swap{
		ID: "ee01000000000006", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
		State: StateDraft, Key: myKey, SecretHash: hash, AmountSats: 100_000,
		DestAddr: regtestDest, LockTime: lockFuture,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			HtlcID: goodID, VerifiedHtlcID: goodID,
		},
	}
	if err := store.Save(pkhSw); err != nil {
		t.Fatalf("Save pkhSw: %v", err)
	}
	builtPkh, err := m.SetCounterpartyPKH(pkhSw.ID, hex.EncodeToString(peerKey.PKH))
	if err != nil {
		t.Fatalf("SetCounterpartyPKH: %v", err)
	}
	if builtPkh.Zenon.Verified || !builtPkh.Zenon.VerifyPending || builtPkh.Zenon.VerifiedHtlcID != "" {
		t.Fatalf("SetCounterpartyPKH did not reset verdict/VerifiedHtlcID: %+v", builtPkh.Zenon)
	}

	// 7. Should-fix 4: FrontierMomentum or MomentumAt failure must NOT produce
	// Verified=true with VerifiedChainID==0; it stays VerifyPending=true.
	failFrontier = true
	gotNoMom, _, verr := m.VerifyZenon(t.Context(), initZnn.ID, goodID)
	if verr == nil || !znn.CheckIncomplete(verr) || gotNoMom.Zenon.Verified || !gotNoMom.Zenon.VerifyPending {
		t.Fatalf("FrontierMomentum failure should stay pending: sw=%+v err=%v", gotNoMom.Zenon, verr)
	}
	failFrontier = false
	failGenesis = true
	gotNoGen, _, verr := m.VerifyZenon(t.Context(), initZnn.ID, goodID)
	if verr == nil || !znn.CheckIncomplete(verr) || gotNoGen.Zenon.Verified || !gotNoGen.Zenon.VerifyPending {
		t.Fatalf("MomentumAt(1) failure should stay pending: sw=%+v err=%v", gotNoGen.Zenon, verr)
	}
	failGenesis = false

	// 8. Should-fix 5 + network canonicalization:
	// Mainnet swap (and empty-network swap) refuses non-mainnet Zenon chain 73404
	// (hard refusal, not pending), and accepts Zenon chain 1. Also testnet3 == testnet.
	mainSw := &Swap{
		ID: "ee01000000000007", Network: "", Role: RoleInitiator, Leg: LegReceive,
		State: StateAwaitingFunding, Key: myKey, Secret: secret, SecretHash: hash,
		AmountSats: 100_000, DestAddr: "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4",
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
		},
	}
	if err := store.Save(mainSw); err != nil {
		t.Fatalf("Save mainSw: %v", err)
	}
	// Empty sw.Network canonicalizes to mainnet, so regtest manager refuses it!
	if _, _, err := m.VerifyZenon(t.Context(), mainSw.ID, goodID); err == nil || !strings.Contains(err.Error(), "switch network") {
		t.Fatalf("regtest manager allowed empty-network (mainnet) swap: %v", err)
	}
	mainMgr := &Manager{Store: store, Chain: &stubBackend{feeRate: 2}, Znn: znn.New(node.URL), Network: "mainnet"}
	chainID = 73404
	gotWrongChain, _, verr := mainMgr.VerifyZenon(t.Context(), mainSw.ID, goodID)
	if verr == nil || znn.CheckIncomplete(verr) || gotWrongChain.Zenon.Verified || gotWrongChain.Zenon.VerifyPending {
		t.Fatalf("mainnet swap accepted Zenon chain 73404: sw=%+v err=%v", gotWrongChain.Zenon, verr)
	}
	chainID = 1
	gotMainChain, _, verr := mainMgr.VerifyZenon(t.Context(), mainSw.ID, goodID)
	if verr != nil || !gotMainChain.Zenon.Verified || gotMainChain.Zenon.VerifiedChainID != 1 {
		t.Fatalf("mainnet swap failed on Zenon chain 1: sw=%+v err=%v", gotMainChain.Zenon, verr)
	}
	if canonNetwork("testnet3") != canonNetwork("testnet") {
		t.Fatal("canonNetwork did not equate testnet3 and testnet")
	}
}
