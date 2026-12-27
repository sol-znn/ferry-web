package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/zenon/ferry-web/wasm/chain"
	"github.com/zenon/ferry-web/wasm/znn"
)

// regtestDest is an arbitrary regtest address used as the payout target in
// tests. Where the coins land is irrelevant to what these tests check; that the
// contract can be spent at all is the point.
const regtestDest = "bcrt1q0rymrte6drs2nvjn73mqsl2meud7nv0dy6tgn4"

func mustKey(t *testing.T) *SwapKey {
	t.Helper()
	k, err := NewSwapKey()
	if err != nil {
		t.Fatalf("NewSwapKey: %v", err)
	}
	return k
}

func TestContractRoundTrip(t *testing.T) {
	refund, redeem := mustKey(t), mustKey(t)
	secret, hash, err := NewSecret()
	if err != nil {
		t.Fatalf("NewSecret: %v", err)
	}
	locktime := time.Now().Add(48 * time.Hour).Unix()

	contract, err := BuildContract(refund.PKH, redeem.PKH, locktime, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}

	got, err := ParseContract(contract)
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	if !bytes.Equal(got.SecretHash, hash) {
		t.Errorf("secret hash: got %x want %x", got.SecretHash, hash)
	}
	if !bytes.Equal(got.PkhRedeem, redeem.PKH) {
		t.Errorf("redeem pkh: got %x want %x", got.PkhRedeem, redeem.PKH)
	}
	if !bytes.Equal(got.PkhRefund, refund.PKH) {
		t.Errorf("refund pkh: got %x want %x", got.PkhRefund, refund.PKH)
	}
	if got.LockTime != locktime {
		t.Errorf("locktime: got %d want %d", got.LockTime, locktime)
	}
	if got.SecretSize != SecretSize {
		t.Errorf("secret size: got %d want %d", got.SecretSize, SecretSize)
	}
	if len(secret) != SecretSize {
		t.Errorf("secret length: got %d want %d", len(secret), SecretSize)
	}
}

// TestParseRejectsNonTemplate makes sure a script that merely resembles the
// contract is refused. Accepting a near-miss is how a counterparty sneaks in a
// contract that does not actually pay you.
func TestParseRejectsNonTemplate(t *testing.T) {
	refund, redeem := mustKey(t), mustKey(t)
	_, hash, _ := NewSecret()
	locktime := time.Now().Add(24 * time.Hour).Unix()

	good, err := BuildContract(refund.PKH, redeem.PKH, locktime, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}

	cases := map[string][]byte{
		"empty":            {},
		"truncated":        good[:len(good)-1],
		"trailing garbage": append(append([]byte{}, good...), txscript.OP_NOP),
		"plain p2pkh": func() []byte {
			s, _ := txscript.NewScriptBuilder().
				AddOp(txscript.OP_DUP).AddOp(txscript.OP_HASH160).
				AddData(redeem.PKH).AddOp(txscript.OP_EQUALVERIFY).
				AddOp(txscript.OP_CHECKSIG).Script()
			return s
		}(),
	}
	for name, script := range cases {
		if _, err := ParseContract(script); err == nil {
			t.Errorf("%s: expected ParseContract to reject the script, got nil error", name)
		}
	}
}

// TestParseRejectsWrongSecretSize covers the exact attack the OP_SIZE clause
// exists to prevent: a contract whose preimage length differs from what the
// other chain accepts.
func TestParseRejectsWrongSecretSize(t *testing.T) {
	refund, redeem := mustKey(t), mustKey(t)
	_, hash, _ := NewSecret()

	script := buildTemplate(t, 16, hash, redeem.PKH, time.Now().Unix(), refund.PKH)
	if _, err := ParseContract(script); err == nil {
		t.Fatal("expected a contract with a 16-byte secret size to be rejected")
	}
}

// buildTemplate emits the swap contract shape with every parameter under the
// caller's control, so a test can produce the near-misses BuildContract itself
// refuses to make. A counterparty is not obliged to build theirs with this
// tool, so the parser has to be tested against scripts it would never emit.
func buildTemplate(t *testing.T, secretSize int64, hash, pkhRedeem []byte,
	locktime int64, pkhRefund []byte) []byte {
	t.Helper()
	b := txscript.NewScriptBuilder()
	b.AddOp(txscript.OP_IF)
	b.AddOp(txscript.OP_SIZE)
	b.AddInt64(secretSize)
	b.AddOp(txscript.OP_EQUALVERIFY)
	b.AddOp(txscript.OP_SHA256)
	b.AddData(hash)
	b.AddOp(txscript.OP_EQUALVERIFY)
	b.AddOp(txscript.OP_DUP)
	b.AddOp(txscript.OP_HASH160)
	b.AddData(pkhRedeem)
	b.AddOp(txscript.OP_ELSE)
	b.AddInt64(locktime)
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

func TestExtractSecret(t *testing.T) {
	secret, hash, _ := NewSecret()
	contract := []byte{0x01, 0x02}
	sig, pub := bytes.Repeat([]byte{0xAB}, 71), bytes.Repeat([]byte{0xCD}, 33)

	sigScript, err := RedeemSigScript(contract, sig, pub, secret)
	if err != nil {
		t.Fatalf("RedeemSigScript: %v", err)
	}
	got, err := ExtractSecret([][]byte{sigScript}, hash)
	if err != nil {
		t.Fatalf("ExtractSecret: %v", err)
	}
	if !bytes.Equal(got, secret) {
		t.Errorf("got %x want %x", got, secret)
	}

	// A refund reveals nothing, so extraction must fail rather than return
	// something bogus.
	refundScript, err := RefundSigScript(contract, sig, pub)
	if err != nil {
		t.Fatalf("RefundSigScript: %v", err)
	}
	if _, err := ExtractSecret([][]byte{refundScript}, hash); err == nil {
		t.Error("expected no secret to be found in a refund signature script")
	}
}

// TestSpendPathsVerify builds both spending transactions and runs them through
// the script engine, which is the same check bitcoind performs.
func TestSpendPathsVerify(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	refundKey, redeemKey := mustKey(t), mustKey(t)
	secret, hash, _ := NewSecret()
	locktime := time.Now().Add(-time.Hour).Unix() // already expired, so refund is valid

	contract, err := BuildContract(refundKey.PKH, redeemKey.PKH, locktime, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	addr, err := ContractAddress(contract, params)
	if err != nil {
		t.Fatalf("ContractAddress: %v", err)
	}
	t.Logf("contract address: %s", addr)

	funding := FundingOutput{
		TxID:  "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a",
		Vout:  0,
		Value: 100_000,
	}

	// buildSpend runs the script engine internally, so a nil error here means
	// the transaction actually satisfies the contract.
	redeemTx, err := BuildRedeem(contract, funding, redeemKey, secret, regtestDest, 2.0, params)
	if err != nil {
		t.Fatalf("BuildRedeem: %v", err)
	}
	if redeemTx.Value+redeemTx.Fee != funding.Value {
		t.Errorf("redeem value %d + fee %d != funding %d", redeemTx.Value, redeemTx.Fee, funding.Value)
	}

	refundTx, err := BuildRefund(contract, funding, refundKey, regtestDest, 2.0, params)
	if err != nil {
		t.Fatalf("BuildRefund: %v", err)
	}
	if refundTx.Value+refundTx.Fee != funding.Value {
		t.Errorf("refund value %d + fee %d != funding %d", refundTx.Value, refundTx.Fee, funding.Value)
	}

	// The redeem transaction must carry the secret where the counterparty can
	// find it: this is the whole cross-chain mechanism.
	tx, err := DecodeRawTx(redeemTx.RawHex)
	if err != nil {
		t.Fatalf("DecodeRawTx: %v", err)
	}
	found, err := ExtractSecret([][]byte{tx.TxIn[0].SignatureScript}, hash)
	if err != nil {
		t.Fatalf("secret not recoverable from the redeem transaction: %v", err)
	}
	if !bytes.Equal(found, secret) {
		t.Errorf("recovered %x want %x", found, secret)
	}
}

// TestBuildRedeemRejectsWrongSecret guards the check that stops a bad preimage
// from producing an unbroadcastable transaction.
func TestBuildRedeemRejectsWrongSecret(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	refundKey, redeemKey := mustKey(t), mustKey(t)
	_, hash, _ := NewSecret()
	other, _, _ := NewSecret()

	contract, _ := BuildContract(refundKey.PKH, redeemKey.PKH, time.Now().Add(time.Hour).Unix(), hash)
	funding := FundingOutput{
		TxID:  "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a",
		Value: 100_000,
	}

	if _, err := BuildRedeem(contract, funding, redeemKey, other, regtestDest, 2.0, params); err == nil {
		t.Fatal("expected BuildRedeem to reject a secret that does not match the hash")
	}
}

func TestDecimalToBaseUnits(t *testing.T) {
	cases := []struct {
		in       string
		decimals int
		want     string
		wantErr  bool
	}{
		{"1", 8, "100000000", false},
		{"1.5", 8, "150000000", false},
		{"0.00000001", 8, "1", false},
		{"10", 0, "10", false},
		{"1.234", 2, "", true}, // more places than the token has
		{"-1", 8, "", true},
		{"abc", 8, "", true},
		{"", 8, "", true},
	}
	for _, c := range cases {
		got, err := decimalToBaseUnits(c.in, c.decimals)
		if c.wantErr {
			if err == nil {
				t.Errorf("decimalToBaseUnits(%q, %d): expected an error", c.in, c.decimals)
			}
			continue
		}
		if err != nil {
			t.Errorf("decimalToBaseUnits(%q, %d): %v", c.in, c.decimals, err)
			continue
		}
		if got.String() != c.want {
			t.Errorf("decimalToBaseUnits(%q, %d) = %s, want %s", c.in, c.decimals, got, c.want)
		}
	}
}

func TestOfferRoundTripCarriesNoSecrets(t *testing.T) {
	o := &Offer{
		Version: 1, Network: "regtest", FromRole: RoleInitiator,
		SecretHash: hex.EncodeToString(make([]byte, 32)),
		PKH:        hex.EncodeToString(make([]byte, 20)),
		BTCLeg:     LegSend, AmountSats: 100000,
	}
	enc, err := o.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	back, err := DecodeOffer(enc)
	if err != nil {
		t.Fatalf("DecodeOffer: %v", err)
	}
	if back.SecretHash != o.SecretHash || back.PKH != o.PKH || back.BTCLeg != o.BTCLeg {
		t.Errorf("round trip mismatch: %+v vs %+v", back, o)
	}
	if _, err := DecodeOffer("not-an-offer"); err == nil {
		t.Error("expected DecodeOffer to reject a non-offer string")
	}
}

// The finding: the tokenizer hands back a push's payload whatever opcode
// carried it, so a hash or key wrapped in OP_PUSHDATA1/2/4 parsed as the right
// bytes, audited clean, and produced a contract whose redeem this program's
// own signer then refused under the minimal-push rule -- while the refund
// branch, run by the counterparty, worked. Every parameter position, every
// long push opcode: refused at parse, and the canonical script still accepted.
func TestParseRefusesNonCanonicalPushes(t *testing.T) {
	refund, redeem := mustKey(t), mustKey(t)
	secret, hash, _ := NewSecret()
	locktime := time.Now().Add(48 * time.Hour).Unix()
	canonical, err := BuildContract(refund.PKH, redeem.PKH, locktime, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	if _, err := ParseContract(canonical); err != nil {
		t.Fatalf("the canonical contract was refused: %v", err)
	}

	// The script, as this program lays it out, with each parameter push
	// written by `push` so a test can choose the opcode.
	type pusher func(data []byte) []byte
	minimal := func(data []byte) []byte { return append([]byte{byte(len(data))}, data...) }
	pushdata1 := func(data []byte) []byte { return append([]byte{txscript.OP_PUSHDATA1, byte(len(data))}, data...) }
	pushdata2 := func(data []byte) []byte {
		return append([]byte{txscript.OP_PUSHDATA2, byte(len(data)), 0}, data...)
	}
	pushdata4 := func(data []byte) []byte {
		return append([]byte{txscript.OP_PUSHDATA4, byte(len(data)), 0, 0, 0}, data...)
	}
	lockBytes := func() []byte {
		// Minimal little-endian script number for a positive locktime.
		var out []byte
		for v := locktime; v > 0; v >>= 8 {
			out = append(out, byte(v))
		}
		if out[len(out)-1]&0x80 != 0 {
			out = append(out, 0)
		}
		return out
	}()
	assemble := func(size, hashP, redeemP, lockP, refundP pusher) []byte {
		var b []byte
		b = append(b, txscript.OP_IF, txscript.OP_SIZE)
		b = append(b, size([]byte{SecretSize + 1})...)
		b = append(b, txscript.OP_LESSTHAN, txscript.OP_VERIFY, txscript.OP_SHA256)
		b = append(b, hashP(hash)...)
		b = append(b, txscript.OP_EQUALVERIFY, txscript.OP_DUP, txscript.OP_HASH160)
		b = append(b, redeemP(redeem.PKH)...)
		b = append(b, txscript.OP_ELSE)
		b = append(b, lockP(lockBytes)...)
		b = append(b, txscript.OP_CHECKLOCKTIMEVERIFY, txscript.OP_DROP, txscript.OP_DUP, txscript.OP_HASH160)
		b = append(b, refundP(refund.PKH)...)
		b = append(b, txscript.OP_ENDIF, txscript.OP_EQUALVERIFY, txscript.OP_CHECKSIG)
		return b
	}
	if got := assemble(minimal, minimal, minimal, minimal, minimal); !bytes.Equal(got, canonical) {
		t.Fatalf("the test's assembler does not reproduce BuildContract:\n got %x\nwant %x", got, canonical)
	}

	positions := []struct {
		name string
		with func(p pusher) []byte
	}{
		{"secret size", func(p pusher) []byte { return assemble(p, minimal, minimal, minimal, minimal) }},
		{"secret hash", func(p pusher) []byte { return assemble(minimal, p, minimal, minimal, minimal) }},
		{"redeem pkh", func(p pusher) []byte { return assemble(minimal, minimal, p, minimal, minimal) }},
		{"locktime", func(p pusher) []byte { return assemble(minimal, minimal, minimal, p, minimal) }},
		{"refund pkh", func(p pusher) []byte { return assemble(minimal, minimal, minimal, minimal, p) }},
	}
	encodings := []struct {
		name string
		p    pusher
	}{{"OP_PUSHDATA1", pushdata1}, {"OP_PUSHDATA2", pushdata2}, {"OP_PUSHDATA4", pushdata4}}
	for _, pos := range positions {
		for _, enc := range encodings {
			script := pos.with(enc.p)
			if bytes.Equal(script, canonical) {
				t.Fatalf("%s via %s produced the canonical script; the test is not testing anything", pos.name, enc.name)
			}
			_, err := ParseContract(script)
			if err == nil {
				t.Errorf("%s via %s: accepted a non-canonical contract", pos.name, enc.name)
				continue
			}
			if !strings.Contains(err.Error(), "canonical") {
				t.Errorf("%s via %s: refused, but not for its encoding: %v", pos.name, enc.name, err)
			}
		}
	}

	// And the signer refuses to build a spend of the wrapped script at all --
	// it parses first, and parsing is where the refusal now lives -- while the
	// canonical one's goes through. (What standard policy would do to a spend
	// of the wrapped script is not exercised here: nothing in this program
	// signs one any more, which is the point.)
	funding := FundingOutput{TxID: "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a", Value: 100_000}
	params := &chaincfg.RegressionNetParams
	if _, err := BuildRedeem(canonical, funding, redeem, secret, regtestDest, 2.0, params); err != nil {
		t.Fatalf("the canonical contract's redeem was refused: %v", err)
	}
	wrapped := assemble(minimal, pushdata1, minimal, minimal, minimal)
	if _, err := BuildRedeem(wrapped, funding, redeem, secret, regtestDest, 2.0, params); err == nil ||
		!strings.Contains(err.Error(), "canonical") {
		t.Errorf("the signer built a spend of the non-canonical contract, or refused it for another reason: %v", err)
	}
}

// The canonical rebuild must accept every contract this program itself builds,
// across the locktime encodings AddInt64 produces: four bytes, four bytes with
// a sign-padding fifth, and the top of the 32-bit field.
func TestCanonicalRoundTripAcrossLocktimeWidths(t *testing.T) {
	refund, redeem := mustKey(t), mustKey(t)
	_, hash, _ := NewSecret()
	for _, lock := range []int64{LockTimeThreshold, 0x7fffffff, 0x80000000, MaxLockTime} {
		contract, err := BuildContract(refund.PKH, redeem.PKH, lock, hash)
		if err != nil {
			t.Fatalf("locktime %#x: BuildContract: %v", lock, err)
		}
		got, err := ParseContract(contract)
		if err != nil {
			t.Errorf("locktime %#x: the canonical contract was refused: %v", lock, err)
			continue
		}
		if got.LockTime != lock {
			t.Errorf("locktime %#x round-tripped as %#x", lock, got.LockTime)
		}
	}
}

// A refused contract changes nothing: the swap keeps whatever it had, so a
// bad contract offered after a good one cannot displace it, and a bad one
// offered first leaves nothing for a Zenon create to be built against.
func TestARefusedContractLeavesTheSwapAlone(t *testing.T) {
	m := newManager(t, &stubBackend{feeRate: 2})
	refund := mustKey(t)
	_, hash, _ := NewSecret()
	sw, err := m.Create(CreateParams{Role: RoleParticipant, Leg: LegReceive, AmountSats: 400_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(hash)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	locktime := time.Now().Add(48 * time.Hour).Unix()
	good, err := BuildContract(refund.PKH, sw.Key.PKH, locktime, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	// The same terms, the hash push written with OP_PUSHDATA1.
	i := bytes.Index(good, append([]byte{0x20}, hash...))
	bad := append(append(append([]byte{}, good[:i]...), txscript.OP_PUSHDATA1), good[i:]...)

	if _, err := m.AuditContract(sw.ID, hex.EncodeToString(bad)); err == nil {
		t.Fatal("a non-canonical contract was audited clean")
	}
	got, _ := m.Store.Load(sw.ID)
	if len(got.Contract) != 0 || got.ContractAddr != "" || got.State != StateDraft {
		t.Errorf("a refused contract changed the swap: contract %x addr %q state %q",
			got.Contract, got.ContractAddr, got.State)
	}
	if _, err := m.AuditContract(sw.ID, hex.EncodeToString(good)); err != nil {
		t.Fatalf("the canonical contract was refused: %v", err)
	}
	if _, err := m.AuditContract(sw.ID, hex.EncodeToString(bad)); err == nil {
		t.Fatal("a non-canonical contract was audited clean after a good one")
	}
	got, _ = m.Store.Load(sw.ID)
	if !bytes.Equal(got.Contract, good) {
		t.Errorf("a refused contract displaced the accepted one: %x", got.Contract)
	}
}

// go-zenon's HTLC Unlock checks only len(preimage) <= keyMaxSize with no minimum
// length. BuildContract therefore enforces OP_SIZE < 33 so every non-empty
// preimage that can unlock Zenon (1..32 bytes) can also redeem Bitcoin, while
// rejecting empty and >32-byte preimages.
func TestBoundedContractAcceptsShortPreimages(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	refundKey, redeemKey := mustKey(t), mustKey(t)
	funding := FundingOutput{
		TxID:  "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a",
		Vout:  0,
		Value: 100_000,
	}
	locktime := time.Now().Add(24 * time.Hour).Unix()

	for _, n := range []int{1, 7, 16, 31, 32} {
		secret := bytes.Repeat([]byte{byte(0x40 + n)}, n)
		hash := SHA256(secret)
		contract, err := BuildContract(refundKey.PKH, redeemKey.PKH, locktime, hash)
		if err != nil {
			t.Fatalf("len=%d BuildContract: %v", n, err)
		}
		details, err := ParseContract(contract)
		if err != nil {
			t.Fatalf("len=%d ParseContract: %v", n, err)
		}
		if details.ExactSecretSize {
			t.Fatalf("len=%d ParseContract marked bounded contract as ExactSecretSize", n)
		}
		// BuildRedeem executes the Bitcoin script engine under StandardVerifyFlags.
		spend, err := BuildRedeem(contract, funding, redeemKey, secret, regtestDest, 2.0, params)
		if err != nil {
			t.Fatalf("len=%d BuildRedeem: %v", n, err)
		}
		tx, err := DecodeRawTx(spend.RawHex)
		if err != nil {
			t.Fatalf("len=%d DecodeRawTx: %v", n, err)
		}
		got, err := ExtractSecret([][]byte{tx.TxIn[0].SignatureScript}, hash)
		if err != nil || !bytes.Equal(got, secret) {
			t.Fatalf("len=%d ExtractSecret got %x (%v), want %x", n, got, err, secret)
		}
	}

	// A 33-byte secret must be rejected even if its hash matches.
	tooLong := bytes.Repeat([]byte{0x99}, 33)
	longHash := SHA256(tooLong)
	contract, err := BuildContract(refundKey.PKH, redeemKey.PKH, locktime, longHash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	if _, err := BuildRedeem(contract, funding, redeemKey, tooLong, regtestDest, 2.0, params); err == nil {
		t.Fatal("BuildRedeem accepted a 33-byte preimage")
	}

	// SHA-256("") must be refused on BuildContract, Create, Offer, AuditContract
	// and BuildRedeem, while ParseContract and BuildRefund still allow refunding
	// a pre-existing contract.
	emptyHash := SHA256(nil)
	if _, err := BuildContract(refundKey.PKH, redeemKey.PKH, locktime, emptyHash); err == nil {
		t.Fatal("BuildContract accepted SHA-256 of the empty preimage")
	}
	legacyEmpty := buildTemplate(t, SecretSize, emptyHash, redeemKey.PKH, time.Now().Add(-time.Hour).Unix(), refundKey.PKH)
	if _, err := ParseContract(legacyEmpty); err != nil {
		t.Fatalf("ParseContract blocked parsing an existing SHA-256('') contract for refund: %v", err)
	}
	if _, err := BuildRefund(legacyEmpty, funding, refundKey, regtestDest, 2.0, params); err != nil {
		t.Fatalf("BuildRefund blocked refunding an existing SHA-256('') contract: %v", err)
	}
	if _, err := BuildRedeem(legacyEmpty, funding, redeemKey, []byte{}, regtestDest, 2.0, params); err == nil {
		t.Fatal("BuildRedeem accepted an empty preimage")
	}
}

// Every single 1-byte secret (0x00..0xff) -- including 0x00 (which requires
// OP_DATA_1 0x00 instead of OP_0), 0x01..0x10 (OP_1..OP_16), and 0x81
// (OP_1NEGATE) -- must pass BuildRedeem under StandardVerifyFlags, recover via
// ExtractSecret, and transition Refresh to StateRedeemed with sw.Secret set.
func TestAll256OneByteSecretsRedeemExtractAndRefresh(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	refundKey, redeemKey := mustKey(t), mustKey(t)
	locktime := time.Now().Add(24 * time.Hour).Unix()

	for b := 0; b < 256; b++ {
		secret := []byte{byte(b)}
		hash := SHA256(secret)
		contract, err := BuildContract(refundKey.PKH, redeemKey.PKH, locktime, hash)
		if err != nil {
			t.Fatalf("0x%02x BuildContract: %v", b, err)
		}
		pkScript, err := contractPkScript(contract, params)
		if err != nil {
			t.Fatalf("0x%02x contractPkScript: %v", b, err)
		}
		funding := FundingOutput{
			TxID:        "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a",
			Vout:        0,
			Value:       100_000,
			PkScriptHex: hex.EncodeToString(pkScript),
		}
		spend, err := BuildRedeem(contract, funding, redeemKey, secret, regtestDest, 2.0, params)
		if err != nil {
			t.Fatalf("0x%02x BuildRedeem: %v", b, err)
		}
		tx, err := DecodeRawTx(spend.RawHex)
		if err != nil {
			t.Fatalf("0x%02x DecodeRawTx: %v", b, err)
		}
		got, err := ExtractSecret([][]byte{tx.TxIn[0].SignatureScript}, hash)
		if err != nil || !bytes.Equal(got, secret) {
			t.Fatalf("0x%02x ExtractSecret got %x (%v), want %x", b, got, err, secret)
		}
		// Spot-check the critical minimal-push values (0x00, 0x01, 0x05, 0x10,
		// 0x42, 0x81, 0xff) end-to-end through Manager.Refresh -> absorbSpend.
		if b == 0x00 || b == 0x01 || b == 0x05 || b == 0x10 || b == 0x42 || b == 0x81 || b == 0xff {
			addr, _ := ContractAddress(contract, params)
			backend := &stubBackend{
				feeRate:  2,
				utxos:    []chain.UTXO{{TxID: funding.TxID, Vout: 0, Value: funding.Value}},
				outspend: chain.Outspend{Spent: true, TxID: spend.TxID},
				rawTx:    map[string]string{spend.TxID: spend.RawHex},
			}
			m := newManager(t, backend)
			sw := &Swap{
				ID: "aabbccddeeff0011", Network: "regtest", Role: RoleParticipant, Leg: LegSend,
				State: StateFunded, Key: refundKey, CounterpartyPKH: redeemKey.PKH,
				SecretHash: hash, LockTime: locktime, Contract: contract,
				ContractAddr: addr.String(), AmountSats: funding.Value, DestAddr: regtestDest,
				Funding: &funding,
			}
			if err := m.Store.Save(sw); err != nil {
				t.Fatalf("0x%02x Save: %v", b, err)
			}
			refreshed, err := m.Refresh(t.Context(), sw.ID)
			if err != nil {
				t.Fatalf("0x%02x Refresh: %v", b, err)
			}
			if refreshed.State != StateRedeemed || !bytes.Equal(refreshed.Secret, secret) {
				t.Fatalf("0x%02x Refresh got state=%s secret=%x, want redeemed with %x",
					b, refreshed.State, refreshed.Secret, secret)
			}
		}
	}
}

// Legacy exact-32 contracts already on a participant's record must be blocked
// on re-audit, in FundingCommitBlocker, and in planCreate, while existing
// legacy contracts still work in BuildRedeem, BuildRefund, and Rebuild.
func TestLegacyContractBlockedForParticipantButRecoverable(t *testing.T) {
	params := &chaincfg.RegressionNetParams
	refundKey, redeemKey := mustKey(t), mustKey(t)
	secret, hash, _ := NewSecret()
	lockPast := time.Now().Add(-time.Hour).Unix()
	lockFuture := time.Now().Add(48 * time.Hour).Unix()

	// 1. Legacy contract BuildRedeem, BuildRefund, and offline Rebuild all work.
	legacyPast, err := buildLegacyExactContract(refundKey.PKH, redeemKey.PKH, lockPast, hash)
	if err != nil {
		t.Fatalf("buildLegacyExactContract: %v", err)
	}
	pkScript, _ := contractPkScript(legacyPast, params)
	addr, _ := ContractAddress(legacyPast, params)
	funding := FundingOutput{
		TxID:        "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a",
		Vout:        0,
		Value:       100_000,
		PkScriptHex: hex.EncodeToString(pkScript),
	}
	if _, err := BuildRedeem(legacyPast, funding, redeemKey, secret, regtestDest, 2.0, params); err != nil {
		t.Fatalf("legacy BuildRedeem: %v", err)
	}
	if _, err := BuildRefund(legacyPast, funding, refundKey, regtestDest, 2.0, params); err != nil {
		t.Fatalf("legacy BuildRefund: %v", err)
	}
	wif, _ := btcutil.NewWIF(refundKey.PrivKey(), params, true)
	recJSON, _ := json.Marshal(recoveryFile{
		SwapID: "deadbeef00000001", Network: "regtest", ContractHex: hex.EncodeToString(legacyPast),
		ContractAddr: addr.String(), LockTime: lockPast, PrivateKey: wif.String(),
		DestAddr: regtestDest, Funding: &funding,
	})
	if res, err := Rebuild(RebuildRequest{File: string(recJSON), FeeRate: 2.0}); err != nil || res.Action != "refund" {
		t.Fatalf("legacy Rebuild refund: res=%+v err=%v", res, err)
	}

	// 2. A participant swap that already holds a legacy contract (from an older
	// release) must fail re-audit, report a FundingCommitBlocker, and fail planCreate.
	legacyFuture, _ := buildLegacyExactContract(refundKey.PKH, redeemKey.PKH, lockFuture, hash)
	futurePK, _ := contractPkScript(legacyFuture, params)
	futureAddr, _ := ContractAddress(legacyFuture, params)
	m := newManager(t, &stubBackend{
		feeRate: 2,
		utxos: []chain.UTXO{{
			TxID: funding.TxID, Vout: 0, Value: 400_000,
			Status: chain.Status{Confirmed: true, BlockHeight: 99},
		}},
	})
	sw := &Swap{
		ID: "deadbeef00000002", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateFunded, Key: redeemKey, CounterpartyPKH: refundKey.PKH,
		SecretHash: hash, LockTime: lockFuture, Contract: legacyFuture,
		ContractAddr: futureAddr.String(), AmountSats: 400_000, DestAddr: regtestDest,
		Funding: &FundingOutput{
			TxID: funding.TxID, Vout: 0, Value: 400_000, Confirmed: true,
			BlockHeight: 99, Confirmations: 2, PkScriptHex: hex.EncodeToString(futurePK),
		},
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			ExpirationSeconds: 24 * 3600,
		},
	}
	if err := m.Store.Save(sw); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := m.AuditContract(sw.ID, hex.EncodeToString(legacyFuture)); err == nil {
		t.Fatal("AuditContract returned nil when re-auditing an already-stored legacy contract on a participant")
	}
	if blocker := sw.FundingCommitBlocker(); !strings.Contains(blocker, "exact 32-byte") {
		t.Fatalf("FundingCommitBlocker did not flag legacy contract: %q", blocker)
	}
	plan := &walletBlockPlan{Action: "create", Block: newWalletBlock(1, f03Mine)}
	if err := planCreate(t.Context(), m, sw, f03Mine, &znn.Momentum{Timestamp: time.Now().Unix()}, plan); err == nil || !strings.Contains(err.Error(), "exact 32-byte") {
		t.Fatalf("planCreate error = %v, want exact 32-byte legacy refusal", err)
	}
}

// Raw script-engine check (bypassing BuildRedeem's Go length guard) proving the
// bounded contract script itself rejects a 33-byte preimage under
// StandardVerifyFlags while accepting a 32-byte preimage.
func TestBoundedContractScriptRejects33BytePreimageInVM(t *testing.T) {
	refund, redeem := mustKey(t), mustKey(t)
	longSecret := bytes.Repeat([]byte{0x42}, 33)
	hash := SHA256(longSecret)
	contract, err := BuildContract(refund.PKH, redeem.PKH, 1_750_000_000, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	p2sh, err := contractPkScript(contract, &chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatalf("contractPkScript: %v", err)
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{0xaa}, 0), nil, nil))
	tx.AddTxOut(wire.NewTxOut(390_000, p2sh))
	sig, err := txscript.RawTxInSignature(tx, 0, contract, txscript.SigHashAll, redeem.PrivKey())
	if err != nil {
		t.Fatalf("RawTxInSignature: %v", err)
	}
	sigScript, err := txscript.NewScriptBuilder().
		AddData(sig).
		AddData(redeem.Pub).
		AddData(longSecret).
		AddOp(txscript.OP_TRUE).
		AddData(contract).
		Script()
	if err != nil {
		t.Fatalf("ScriptBuilder: %v", err)
	}
	tx.TxIn[0].SignatureScript = sigScript
	vm, err := txscript.NewEngine(p2sh, tx, 0, txscript.StandardVerifyFlags, nil, nil, 400_000, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := vm.Execute(); err == nil {
		t.Fatal("Bitcoin script VM accepted a 33-byte preimage on the bounded contract")
	}
}

// Finding a participant's own already-locked HTLC that fails verification (for
// example one created with znn-cli's hardcoded keyMaxSize=255) must still
// record its HtlcID as unverified so planCreate refuses to lock a second ZNN
// HTLC under the same hashlock.
func TestFindZenonHtlcRecordsOwnInvalidHtlcToBlockDoubleCreate(t *testing.T) {
	_, hash, _ := NewSecret()
	htlcID := strings.Repeat("c4", 32)
	payeeBytes, err := znn.ParseAddress(f03Attacker)
	if err != nil {
		t.Fatalf("ParseAddress: %v", err)
	}
	createData, err := znn.PackCreate(payeeBytes, time.Now().Add(20*time.Hour).Unix(), 1, 255, hash)
	if err != nil {
		t.Fatalf("PackCreate: %v", err)
	}
	now := time.Now().Unix()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(res any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}
		switch req.Method {
		case "ledger.getAccountBlocksByPage":
			reply(map[string]any{
				"list": []map[string]any{{
					"hash":      htlcID,
					"toAddress": znn.HtlcContractAddress,
					"address":   f03Mine,
					"data":      base64.StdEncoding.EncodeToString(createData),
					"height":    1,
				}},
				"count": 1,
				"more":  false,
			})
		case "embedded.htlc.getById":
			reply(map[string]any{
				"id":             htlcID,
				"timeLocked":     f03Mine,
				"hashLocked":     f03Attacker,
				"tokenStandard":  znn.ZnnTokenStandard,
				"amount":         "1000000000",
				"expirationTime": now + 20*3600,
				"hashType":       1,
				"keyMaxSize":     255,
				"hashLock":       base64.StdEncoding.EncodeToString(hash),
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

	refundKey, redeemKey := mustKey(t), mustKey(t)
	lockFuture := now + 48*3600
	contract, err := BuildContract(refundKey.PKH, redeemKey.PKH, lockFuture, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	addr, _ := ContractAddress(contract, &chaincfg.RegressionNetParams)
	pkScript, _ := contractPkScript(contract, &chaincfg.RegressionNetParams)
	funding := FundingOutput{
		TxID: strings.Repeat("55", 32), Vout: 0, Value: 400_000,
		Confirmed: true, BlockHeight: 99, Confirmations: 2,
		PkScriptHex: hex.EncodeToString(pkScript),
	}
	m := newManager(t, &stubBackend{
		feeRate: 2,
		utxos: []chain.UTXO{{
			TxID: funding.TxID, Vout: 0, Value: 400_000,
			Status: chain.Status{Confirmed: true, BlockHeight: 99},
		}},
	})
	m.Znn = znn.New(node.URL)

	sw := &Swap{
		ID: "deadbeef00000003", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateFunded, Key: redeemKey, CounterpartyPKH: refundKey.PKH,
		SecretHash: hash, LockTime: lockFuture, Contract: contract,
		ContractAddr: addr.String(), AmountSats: 400_000, DestAddr: regtestDest,
		Funding: &funding,
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker,
			TokenStandard: znn.ZnnTokenStandard, AmountDisplay: "10",
			ExpirationSeconds: 20 * 3600,
		},
	}
	if err := m.Store.Save(sw); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, _, verr := m.FindZenonHtlc(t.Context(), sw.ID)
	if verr == nil || !strings.Contains(verr.Error(), "keyMaxSize") {
		t.Fatalf("FindZenonHtlc err = %v, want keyMaxSize rejection", verr)
	}
	if got == nil || got.Zenon.HtlcID != htlcID || got.Zenon.Verified {
		t.Fatalf("FindZenonHtlc did not record own invalid HTLC as unverified: got=%+v", got)
	}

	reloaded, err := m.Store.Load(sw.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.Zenon.HtlcID != htlcID {
		t.Fatalf("stored HtlcID = %q, want %q", reloaded.Zenon.HtlcID, htlcID)
	}
	plan := &walletBlockPlan{Action: "create", Block: newWalletBlock(1, f03Mine)}
	if err := planCreate(t.Context(), m, reloaded, f03Mine, &znn.Momentum{Timestamp: now}, plan); err == nil || !strings.Contains(err.Error(), "already has a Zenon HTLC") {
		t.Fatalf("planCreate after FindZenonHtlc err = %v, want already-has-HTLC refusal", err)
	}
}

// An oversized (>32-byte) preimage matching the swap's hash in a Zenon unlock
// call must be surfaced explicitly in both Refresh (logged once, not misreported
// as "not unlocked yet") and VerifyZenon (on the missing-entry recovery path).
func TestOversizedPreimageSurfacedInRefreshAndVerifyZenon(t *testing.T) {
	oversized := bytes.Repeat([]byte{0x77}, 40)
	hash := SHA256(oversized)
	htlcID := strings.Repeat("d5", 32)
	unlockData, err := znn.PackUnlock(bytes.Repeat([]byte{0xd5}, 32), oversized)
	if err != nil {
		t.Fatalf("PackUnlock: %v", err)
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(res any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}
		switch req.Method {
		case "embedded.htlc.getById":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32000, "message": "data non existent"},
			})
		case "ledger.getAccountBlockByHash":
			reply(map[string]any{
				"hash":      htlcID,
				"toAddress": znn.HtlcContractAddress,
				"address":   f03Mine,
				"height":    1,
				"confirmationDetail": map[string]any{
					"momentumHeight":    50,
					"momentumTimestamp": time.Now().Unix() - 60,
				},
			})
		case "ledger.getAccountBlocksByPage":
			var addr string
			if len(req.Params) > 0 {
				_ = json.Unmarshal(req.Params[0], &addr)
			}
			if addr == f03Attacker {
				reply(map[string]any{
					"list": []map[string]any{{
						"hash":      strings.Repeat("e6", 32),
						"toAddress": znn.HtlcContractAddress,
						"address":   f03Attacker,
						"data":      base64.StdEncoding.EncodeToString(unlockData),
						"height":    1,
					}},
					"count": 1,
					"more":  false,
				})
				return
			}
			reply(map[string]any{"list": []any{}, "count": 0, "more": false})
		default:
			reply(nil)
		}
	}))
	t.Cleanup(node.Close)

	refundKey, redeemKey := mustKey(t), mustKey(t)
	lockFuture := time.Now().Add(48 * time.Hour).Unix()
	contract, err := BuildContract(refundKey.PKH, redeemKey.PKH, lockFuture, hash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	addr, _ := ContractAddress(contract, &chaincfg.RegressionNetParams)

	m := newManager(t, &stubBackend{feeRate: 2})
	m.Znn = znn.New(node.URL)
	sw := &Swap{
		ID: "deadbeef00000004", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateFunded, Key: redeemKey, CounterpartyPKH: refundKey.PKH,
		SecretHash: hash, AmountSats: 400_000,
		LockTime: lockFuture, Contract: contract, ContractAddr: addr.String(),
		Zenon: ZenonLeg{
			SelfAddress: f03Mine, PeerAddress: f03Attacker, HtlcID: htlcID,
		},
	}
	if err := m.Store.Save(sw); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Refresh surfaces the oversized preimage once and does NOT log the normal
	// "watching ... not unlocked yet" note.
	ref1, err := m.Refresh(t.Context(), sw.ID)
	if err != nil {
		t.Fatalf("Refresh 1: %v", err)
	}
	ref2, err := m.Refresh(t.Context(), sw.ID)
	if err != nil {
		t.Fatalf("Refresh 2: %v", err)
	}
	var warnCount int
	for _, ev := range ref2.Events {
		if strings.Contains(ev.Message, "exceeds Bitcoin's 32-byte script limit") {
			warnCount++
		}
		if ev.Message == noPreimageYetNote {
			t.Fatalf("Refresh logged normal noPreimageYetNote despite oversized preimage: %v", ref1.Events)
		}
	}
	if warnCount != 1 {
		t.Fatalf("oversized preimage warning logged %d times across two refreshes, want 1", warnCount)
	}

	// VerifyZenon on the missing entry also surfaces ErrPreimageTooLong.
	_, _, verr := m.VerifyZenon(t.Context(), sw.ID, htlcID)
	if verr == nil || !strings.Contains(verr.Error(), "exceeds Bitcoin's 32-byte script limit") {
		t.Fatalf("VerifyZenon err = %v, want oversized preimage explanation", verr)
	}
}

// A participant receiving BTC must refuse a legacy exact-32 Bitcoin contract
// because the initiator chose the secret and could unlock the participant's
// Zenon HTLC with a <32-byte preimage that Bitcoin rejects. Meanwhile an
// initiator (who generated their own 32-byte secret) and offline recovery of
// legacy contracts continue to work.
func TestAuditRefusesLegacyExact32ForParticipant(t *testing.T) {
	m := newManager(t, &stubBackend{feeRate: 2})
	refund := mustKey(t)
	shortSecret := bytes.Repeat([]byte{0x11}, 16)
	shortHash := SHA256(shortSecret)
	locktime := time.Now().Add(48 * time.Hour).Unix()

	// Participant receiving BTC: must refuse legacy exact-32 contract.
	part, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegReceive, AmountSats: 400_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(shortHash),
	})
	if err != nil {
		t.Fatalf("Create participant: %v", err)
	}
	legacyForPart, err := buildLegacyExactContract(refund.PKH, part.Key.PKH, locktime, shortHash)
	if err != nil {
		t.Fatalf("buildLegacyExactContract: %v", err)
	}
	if _, err := m.AuditContract(part.ID, hex.EncodeToString(legacyForPart)); err == nil {
		t.Fatal("AuditContract accepted a legacy exact-32 contract for a participant")
	}

	// Same participant must accept the new bounded contract, record the 16-byte
	// preimage via SetSecret, and round-trip through Store export/import.
	boundedForPart, err := BuildContract(refund.PKH, part.Key.PKH, locktime, shortHash)
	if err != nil {
		t.Fatalf("BuildContract: %v", err)
	}
	if _, err := m.AuditContract(part.ID, hex.EncodeToString(boundedForPart)); err != nil {
		t.Fatalf("AuditContract rejected bounded contract: %v", err)
	}
	if _, err := m.SetSecret(part.ID, hex.EncodeToString(shortSecret)); err != nil {
		t.Fatalf("SetSecret rejected 16-byte preimage: %v", err)
	}
	exported, err := m.Store.Export()
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	otherStore := NewStore(NewMemStorage())
	added, _, rejected, err := otherStore.Import(exported)
	if err != nil || added != 1 || rejected != 0 {
		t.Fatalf("Import of short-preimage swap failed: added=%d rejected=%d err=%v", added, rejected, err)
	}

	// Initiator receiving BTC (who chose their own 32-byte secret): canonical
	// legacy exact-32 contract is still accepted.
	initSw, err := m.Create(CreateParams{
		Role: RoleInitiator, Leg: LegReceive, AmountSats: 400_000,
		DestAddr: regtestDest,
	})
	if err != nil {
		t.Fatalf("Create initiator: %v", err)
	}
	legacyForInit, err := buildLegacyExactContract(refund.PKH, initSw.Key.PKH, locktime, initSw.SecretHash)
	if err != nil {
		t.Fatalf("buildLegacyExactContract initiator: %v", err)
	}
	if _, err := m.AuditContract(initSw.ID, hex.EncodeToString(legacyForInit)); err != nil {
		t.Fatalf("AuditContract rejected canonical legacy contract for initiator: %v", err)
	}

	// Participant Create must also reject SHA-256("").
	if _, err := m.Create(CreateParams{
		Role: RoleParticipant, Leg: LegReceive, AmountSats: 400_000,
		DestAddr: regtestDest, SecretHashHex: hex.EncodeToString(SHA256(nil)),
	}); err == nil {
		t.Fatal("Create accepted SHA-256 of the empty preimage")
	}
}
