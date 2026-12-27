package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zenon/ferry-web/wasm/chain"
	"github.com/zenon/ferry-web/wasm/znn"
)

// diffSignedBlock is the check that runs after the wallet has already acted, so
// what it must not do is stay quiet. Every case below is a way the published
// block can differ from the one this page built, and the one that matters most
// is the first: the extension re-reads its selected account at signing time, so
// the account that signs is not necessarily the account it reported.

func proposal() *walletBlock {
	b := newWalletBlock(69, "z1qq6eg8n43g032hanpsfp02qcdmv7zfj3y2lt5d")
	b.Amount = "1000000000"
	b.TokenStandard = "zts1znnxxxxxxxxxxxxx9z4ulx"
	b.Data = "XH5xEAAA"
	return b
}

// signedFrom renders a proposal the way the wallet's toJson would, with the
// fields it fills in itself added.
func signedFrom(b *walletBlock) map[string]any {
	return map[string]any{
		"address":         b.Address,
		"chainIdentifier": float64(b.ChainIdentifier),
		"toAddress":       b.ToAddress,
		"amount":          b.Amount,
		"tokenStandard":   b.TokenStandard,
		"data":            b.Data,
		// The wallet's own, and deliberately not compared.
		"height":       float64(42),
		"previousHash": "aa",
		"nonce":        "0000000000000001",
		"signature":    "not-compared",
	}
}

func TestDiffSignedBlockAccepts(t *testing.T) {
	if got := diffSignedBlock(proposal(), signedFrom(proposal())); len(got) != 0 {
		t.Errorf("an untouched block was reported as changed: %v", got)
	}
}

func TestDiffSignedBlockCatchesADifferentSigner(t *testing.T) {
	signed := signedFrom(proposal())
	signed["address"] = "z1qzsomewhereelsexxxxxxxxxxxxxxxxxxxxxxx"
	got := diffSignedBlock(proposal(), signed)
	if len(got) != 1 || !strings.Contains(got[0], "signed by") {
		t.Fatalf("a different signing account was not reported: %v", got)
	}
}

func TestDiffSignedBlockCatchesTheRest(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"chain":  func(m map[string]any) { m["chainIdentifier"] = float64(1) },
		"payee":  func(m map[string]any) { m["toAddress"] = "z1qzsomewhereelsexxxxxxxxxxxxxxxxxxxxxxx" },
		"data":   func(m map[string]any) { m["data"] = "different" },
		"token":  func(m map[string]any) { m["tokenStandard"] = "zts1qsrxxxxxxxxxxxxxmrhjll" },
		"amount": func(m map[string]any) { m["amount"] = "1" },
	} {
		signed := signedFrom(proposal())
		mutate(signed)
		if got := diffSignedBlock(proposal(), signed); len(got) == 0 {
			t.Errorf("a changed %s was not reported", name)
		}
	}
}

// A wallet that reports nothing back must not read as a wallet that agreed.
// There is nothing to compare, so there is nothing to say -- the create's own
// verification against the chain is what covers this case, and inventing a
// mismatch here would block a swap over a field the extension simply omits.
func TestDiffSignedBlockWithNothingToCompare(t *testing.T) {
	if got := diffSignedBlock(proposal(), nil); got != nil {
		t.Errorf("an absent signed block produced findings: %v", got)
	}
	if got := diffSignedBlock(nil, signedFrom(proposal())); got != nil {
		t.Errorf("an absent proposal produced findings: %v", got)
	}
	// A partial block is compared on what it does carry, and silent on the rest.
	if got := diffSignedBlock(proposal(), map[string]any{"height": float64(3)}); len(got) != 0 {
		t.Errorf("a block carrying none of the compared fields produced findings: %v", got)
	}
}

// The amount arrives as a string from toJson, but a JSON number is what a
// hand-assembled payload carries, and reporting a mismatch between 1000000000
// and 1000000000 would block a swap over a type.
func TestDiffSignedBlockAmountAsNumber(t *testing.T) {
	signed := signedFrom(proposal())
	signed["amount"] = float64(1000000000)
	if got := diffSignedBlock(proposal(), signed); len(got) != 0 {
		t.Errorf("a numeric amount was reported as a mismatch: %v", got)
	}
}

func TestSameEndpoint(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"http://127.0.0.1:35997", "http://127.0.0.1:35997", true},
		{"http://127.0.0.1:35997/", "http://127.0.0.1:35997", true},
		{"HTTP://127.0.0.1:35997", "http://127.0.0.1:35997", true},
		// Almost always the same node, and deliberately not claimed to be:
		// the momentum comparison is what proves it.
		{"ws://127.0.0.1:35998", "http://127.0.0.1:35997", false},
		{"", "http://127.0.0.1:35997", false},
	} {
		if got := sameEndpoint(tc.a, tc.b); got != tc.want {
			t.Errorf("sameEndpoint(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// The participant's Zenon HTLC answers the initiator's Bitcoin funding, so it
// waits for that funding to be real: present, covering the amount, mined, and
// still unspent. Judged off the record first -- which is what the card shows --
// and then off the chain, because a record is only as current as the last poll.
func TestCounterLegFundingGate(t *testing.T) {
	const txid = "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a"
	// The participant receiving BTC in a Bitcoin-initiated swap: the one shape
	// that waits.
	waits := func(f *FundingOutput) *Swap {
		return &Swap{Role: RoleParticipant, Leg: LegReceive, State: StateFunded,
			AmountSats: 400_000, ContractAddr: "bcrt1qcontract", Funding: f}
	}
	mined := chain.Status{Confirmed: true, BlockHeight: 100}

	t.Run("the record", func(t *testing.T) {
		cases := []struct {
			name string
			sw   *Swap
			want string // "" means committed
		}{
			{"nothing seen", waits(nil), "not been seen"},
			{"in the mempool", waits(&FundingOutput{TxID: txid, Value: 400_000}), "mempool"},
			{"short", waits(&FundingOutput{TxID: txid, Value: 100_000, Confirmed: true, Confirmations: 3}), "400000 sat was agreed"},
			{"mined and full", waits(&FundingOutput{TxID: txid, Value: 400_000, Confirmed: true, Confirmations: 1}), ""},
		}
		type c = struct {
			name string
			sw   *Swap
			want string
		}
		full := func() *FundingOutput {
			return &FundingOutput{TxID: txid, Value: 400_000, Confirmed: true, Confirmations: 6}
		}
		spent := waits(full())
		spent.State = StateRefunded
		// Confirmed, full, and still sitting there -- but the timelock has
		// passed, so it is the counterparty's to take back the moment ZNN is
		// locked against it.
		expired := waits(full())
		expired.State = StateExpired
		expired.LockTime = time.Now().Add(-time.Hour).Unix()
		// Not expired yet, but too close: a Zenon leg has to expire before the
		// Bitcoin contract by MinLegGap and still live MinLegRemaining.
		tooClose := waits(full())
		tooClose.LockTime = time.Now().Add(MinLegGap + MinLegRemaining - time.Minute).Unix()
		roomy := waits(full())
		roomy.LockTime = time.Now().Add(MinLegGap + MinLegRemaining + time.Hour).Unix()
		cases = append(cases,
			c{"spent", spent, "already been spent"},
			c{"expired", expired, "timelock has passed"},
			c{"locktime too close", tooClose, "too close"},
			c{"locktime with room", roomy, ""},
		)
		for _, c := range cases {
			got := c.sw.FundingCommitBlocker()
			if c.want == "" && got != "" {
				t.Errorf("%s: blocked by %q, want committed", c.name, got)
			}
			if c.want != "" && !strings.Contains(got, c.want) {
				t.Errorf("%s: blocker %q does not mention %q", c.name, got, c.want)
			}
			if c.sw.FundingCommitted() != (got == "") {
				t.Errorf("%s: FundingCommitted disagrees with the blocker", c.name)
			}
		}
	})

	t.Run("the shapes that do not wait", func(t *testing.T) {
		// The Zenon leg is the initiator's: it goes first, before any Bitcoin
		// exists to wait for. And the side that funds Bitcoin never creates.
		for _, sw := range []*Swap{
			{Role: RoleInitiator, Leg: LegReceive},
			{Role: RoleInitiator, Leg: LegSend},
			{Role: RoleParticipant, Leg: LegSend},
		} {
			if sw.ZenonCreateWaitsOnBtc() {
				t.Errorf("%s/%s waits on Bitcoin funding", sw.Role, sw.Leg)
			}
			if b := sw.FundingCommitBlocker(); b != "" {
				t.Errorf("%s/%s with no funding is blocked: %q", sw.Role, sw.Leg, b)
			}
			// A chain that cannot be read must not matter here, because it is
			// never asked.
			if err := requireCounterLegFunding(context.Background(), failingBackend{}, sw); err != nil {
				t.Errorf("%s/%s consulted the chain: %v", sw.Role, sw.Leg, err)
			}
		}
	})

	t.Run("the chain, freshly", func(t *testing.T) {
		sw := waits(&FundingOutput{TxID: txid, Vout: 0, Value: 400_000, Confirmed: true, Confirmations: 2})
		cases := []struct {
			name    string
			backend chain.Backend
			want    string
		}{
			{"still there", &stubBackend{utxos: []chain.UTXO{{TxID: txid, Value: 400_000, Status: mined}}}, ""},
			{"gone", &stubBackend{utxos: nil}, "no longer unspent"},
			{"replaced by a short one", &stubBackend{utxos: []chain.UTXO{{TxID: txid, Value: 50_000, Status: mined}}}, "400000 sat was agreed"},
			{"unmined again", &stubBackend{utxos: []chain.UTXO{{TxID: txid, Value: 400_000}}}, "mempool"},
			// The address holds money, but not the outpoint this swap adopted:
			// a different transaction, or the same one's other output. Neither
			// is the funding, whatever its value.
			{"another output at the address", &stubBackend{utxos: []chain.UTXO{{TxID: "2222222222222222222222222222222222222222222222222222222222222222", Value: 400_000, Status: mined}}}, "no longer unspent"},
			{"same txid, other vout", &stubBackend{utxos: []chain.UTXO{{TxID: txid, Vout: 1, Value: 400_000, Status: mined}}}, "no longer unspent"},
			{"unreadable", failingBackend{}, "could not re-read"},
		}
		for _, c := range cases {
			err := requireCounterLegFunding(context.Background(), c.backend, sw)
			if c.want == "" && err != nil {
				t.Errorf("%s: refused: %v", c.name, err)
			}
			if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("%s: got %v, want a refusal mentioning %q", c.name, err, c.want)
			}
		}
		// Depth is counted against the tip the stub reports (100): a funding in
		// block 100 is one deep, so a two-deep rule refuses it and a one-deep
		// rule does not.
		fresh := &stubBackend{utxos: []chain.UTXO{{TxID: txid, Value: 400_000, Status: mined}}}
		if err := checkFundingOnChain(context.Background(), fresh, sw, 2); err == nil ||
			!strings.Contains(err.Error(), "1 of the 2 confirmations") {
			t.Errorf("a one-deep funding passed a two-deep rule: %v", err)
		}
		if err := checkFundingOnChain(context.Background(), fresh, sw, 1); err != nil {
			t.Errorf("a one-deep funding failed a one-deep rule: %v", err)
		}
		// The output is there and mined, but the tip cannot be read, so the
		// depth cannot be counted. Not counted is not enough.
		noTip := tipFails{fresh}
		if err := checkFundingOnChain(context.Background(), noTip, sw, 1); err == nil ||
			!strings.Contains(err.Error(), "chain tip") {
			t.Errorf("an unreadable tip did not refuse: %v", err)
		}
	})
}

// tipFails is a working backend whose tip cannot be read.
type tipFails struct{ *stubBackend }

func (tipFails) TipHeight(context.Context) (int64, error) { return 0, errors.New("tip unreadable") }

// The sign-time gate, through the call table the page uses: the same refusal
// planCreate makes, available on its own so it can run right before a block
// is handed over. Both answers here come without a chain -- one shape never
// asks, the other is refused on the record first.
func TestFundingCheckThroughTheAPI(t *testing.T) {
	a := &API{Store: NewStore(NewMemStorage())}
	settings := `"settings":{"network":"regtest","btcEsplora":"http://127.0.0.1:1"}`
	save := func(sw *Swap) {
		t.Helper()
		if err := a.Store.Save(sw); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	// The Zenon-initiated ordering: this side's HTLC goes first, and there is
	// no Bitcoin to wait for.
	first := &Swap{ID: "aabbccddeeff0055", Network: "regtest", Role: RoleInitiator, Leg: LegReceive,
		State: StateDraft, Key: mustKey(t), AmountSats: 400_000}
	save(first)
	var okResp struct {
		OK    bool   `json:"ok"`
		Waits bool   `json:"waits"`
		Error string `json:"error"`
	}
	raw := a.Call("fundingCheck", []byte(`{"id":"`+first.ID+`",`+settings+`}`))
	if err := json.Unmarshal(raw, &okResp); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if !okResp.OK || okResp.Waits || okResp.Error != "" {
		t.Errorf("the Zenon-initiated shape did not pass cleanly: %s", raw)
	}

	// The Bitcoin-initiated participant with nothing funded: refused, and
	// refused before any chain is consulted (the Esplora above is a dead port).
	waiting := &Swap{ID: "aabbccddeeff0066", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateAwaitingFunding, Key: mustKey(t), AmountSats: 400_000}
	save(waiting)
	raw = a.Call("fundingCheck", []byte(`{"id":"`+waiting.ID+`",`+settings+`}`))
	var refusal struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &refusal); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if !strings.Contains(refusal.Error, "not locking ZNN yet") ||
		!strings.Contains(refusal.Error, "not been seen") {
		t.Errorf("the waiting shape was not refused on the record: %s", raw)
	}

	// The waiting shape with funding that IS settled: the record passes, and
	// the chain is asked. Served by a stub Esplora, so this exercises the real
	// client, the real URL building, and the real JSON -- the whole path the
	// page's sign-time call takes -- rather than the helper on its own.
	esplora := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/utxo"):
			fmt.Fprintf(w, `[{"txid":%q,"vout":0,"value":400000,"status":{"confirmed":true,"block_height":100}}]`,
				"5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a")
		case r.URL.Path == "/blocks/tip/height":
			fmt.Fprint(w, "100")
		default:
			http.NotFound(w, r)
		}
	}))
	defer esplora.Close()
	settled := &Swap{ID: "aabbccddeeff0077", Network: "regtest", Role: RoleParticipant, Leg: LegReceive,
		State: StateFunded, Key: mustKey(t), AmountSats: 400_000, ContractAddr: "bcrt1qcontract",
		LockTime: time.Now().Add(48 * time.Hour).Unix(),
		Funding: &FundingOutput{TxID: "5ae77294d1bd1dea7fce8b235ae89b80585424aeaa907f181282db9ed9b9fd0a",
			Value: 400_000, Confirmed: true, Confirmations: 1}}
	save(settled)
	live := `"settings":{"network":"regtest","btcEsplora":"` + esplora.URL + `"}`
	raw = a.Call("fundingCheck", []byte(`{"id":"`+settled.ID+`",`+live+`}`))
	if err := json.Unmarshal(raw, &okResp); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if !okResp.OK || !okResp.Waits || okResp.Error != "" {
		t.Errorf("settled funding did not pass the live check: %s", raw)
	}
	// The same swap, but the chain now says the output is gone.
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/utxo") {
			fmt.Fprint(w, "[]")
			return
		}
		fmt.Fprint(w, "100")
	}))
	defer gone.Close()
	raw = a.Call("fundingCheck", []byte(`{"id":"`+settled.ID+`","settings":{"network":"regtest","btcEsplora":"`+gone.URL+`"}}`))
	if !strings.Contains(string(raw), "no longer unspent") {
		t.Errorf("a vanished output passed the live check: %s", raw)
	}

	// A stray field is refused like everywhere else on this boundary.
	raw = a.Call("fundingCheck", []byte(`{"id":"`+first.ID+`","force":true,`+settings+`}`))
	if !strings.Contains(string(raw), "error") {
		t.Errorf("an unknown field was accepted: %s", raw)
	}
}

// failingBackend answers every question with an error, for the checks that
// must refuse on a chain they cannot read -- and the shapes that must never
// ask.
type failingBackend struct{}

func (failingBackend) TipHeight(context.Context) (int64, error) {
	return 0, errors.New("node down")
}
func (failingBackend) AddressUTXOs(context.Context, string) ([]chain.UTXO, error) {
	return nil, errors.New("node down")
}
func (failingBackend) TxStatus(context.Context, string) (chain.Status, error) {
	return chain.Status{}, errors.New("node down")
}
func (failingBackend) RawTx(context.Context, string) (string, error) {
	return "", errors.New("node down")
}
func (failingBackend) OutspendOf(context.Context, string, uint32) (*chain.Outspend, error) {
	return nil, errors.New("node down")
}
func (failingBackend) FeeRate(context.Context, int) (float64, error) {
	return 0, errors.New("node down")
}
func (failingBackend) BlockHashAt(context.Context, int64) (string, error) {
	return "", errors.New("node down")
}
func (failingBackend) Broadcast(context.Context, string) (string, error) {
	return "", errors.New("node down")
}
func (failingBackend) Name() string { return "failing" }

// A Zenon amount is a term of the trade that ends up in a printed command, so
// it is a plain decimal or it is refused -- at the form and at the offer, the
// two doors it comes in by. A stranger's offer carrying a line break inside
// its amount is the case that matters: printed, it would be a line in the
// receiver's terminal.
func TestZenonAmountsAreCanonical(t *testing.T) {
	for _, good := range []string{"", "10", "0.5", "1.25", "100000000"} {
		if err := canonicalZenonAmount(good); err != nil {
			t.Errorf("%q refused: %v", good, err)
		}
	}
	for _, bad := range []string{"10\nprintf PWNED", "10\r\n", "1e3", "+10", "-1", "1,000", "ten", ".5", "5."} {
		if err := canonicalZenonAmount(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}

	// The offer door.
	base := Offer{Version: 1, Network: "regtest", FromRole: RoleInitiator, BTCLeg: LegSend,
		SecretHash: strings.Repeat("ab", 32), PKH: strings.Repeat("cd", 20), AmountSats: 400_000}
	fine := base
	fine.ZenonAmt = "10"
	enc, err := fine.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := DecodeOffer(enc); err != nil {
		t.Errorf("a plain amount in an offer was refused: %v", err)
	}
	evil := base
	evil.ZenonAmt = "10\nznn-cli htlc.create ATTACKER"
	enc, err = evil.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := DecodeOffer(enc); err == nil || !strings.Contains(err.Error(), "plain decimal") {
		t.Errorf("an offer with a line break in its amount was not refused: %v", err)
	}

	// The form door.
	m := newManager(t, &stubBackend{feeRate: 2})
	if _, err := m.Create(CreateParams{Role: RoleInitiator, Leg: LegSend, AmountSats: 400_000,
		DestAddr: regtestDest, ZenonAmount: "10\r\nprintf PWNED"}); err == nil ||
		!strings.Contains(err.Error(), "plain decimal") {
		t.Errorf("a create with a line break in its amount was not refused: %v", err)
	}
	if _, err := m.Create(CreateParams{Role: RoleInitiator, Leg: LegSend, AmountSats: 400_000,
		DestAddr: regtestDest, ZenonAmount: " 1.25 "}); err != nil {
		t.Errorf("a plain amount was refused at create: %v", err)
	}
}

// planCreate enforces MaxZenonCreateLock against BOTH the latest momentum time
// and the local clock, refuses pre-upgrade swaps with excessive BTC locktimes,
// and warns on locks longer than 72h.
func TestPlanCreateCapsExpirationAgainstMomentumAndClock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "embedded.token.getByZts":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
				"tokenStandard": znn.ZnnTokenStandard,
				"decimals":      8,
			}})
		case "embedded.htlc.getProxyUnlockStatus":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": nil})
		}
	}))
	defer srv.Close()

	mgr := &Manager{
		Store:   NewStore(NewMemStorage()),
		Chain:   &stubBackend{feeRate: 2},
		Znn:     znn.New(srv.URL),
		Network: "regtest",
	}
	now := time.Now().UTC().Unix()
	peer := "z1qq6eg8n43g032hanpsfp02qcdmv7zfj3y2lt5d"
	_, hash, _ := NewSecret()

	baseSwap := func(btcLock, expSecs int64) *Swap {
		return &Swap{
			ID: "cc00000000000001", Network: "regtest", Role: RoleInitiator, Leg: LegReceive,
			State: StateAwaitingFunding, Key: mustKey(t), SecretHash: hash, AmountSats: 400_000,
			Contract: []byte{0x51}, ContractAddr: regtestDest, DestAddr: regtestDest,
			LockTime: btcLock,
			Zenon: ZenonLeg{
				SelfAddress:       peer,
				PeerAddress:       peer,
				AmountDisplay:     "10",
				ExpirationSeconds: int(expSecs),
			},
		}
	}

	// 1. Huge ExpirationSeconds (30 days) refused against momentum & clock.
	swHuge := baseSwap(now+48*3600, 30*24*3600)
	p1 := &walletBlockPlan{Block: newWalletBlock(69, peer)}
	if err := planCreate(t.Context(), mgr, swHuge, peer, &znn.Momentum{Timestamp: now}, p1); err == nil ||
		!strings.Contains(err.Error(), "refusing to lock") {
		t.Fatalf("planCreate accepted 30-day ExpirationSeconds: %v", err)
	}

	// 2. Hostile Zenon node serving a far-future momentum timestamp (2035) refused by wall clock.
	swNormal := baseSwap(now+24*3600, 48*3600)
	p2 := &walletBlockPlan{Block: newWalletBlock(69, peer)}
	farFutureMom := &znn.Momentum{Timestamp: now + 365*24*3600}
	if err := planCreate(t.Context(), mgr, swNormal, peer, farFutureMom, p2); err == nil ||
		!strings.Contains(err.Error(), "refusing to lock") {
		t.Fatalf("planCreate accepted far-future momentum timestamp: %v", err)
	}

	// 3. Pre-upgrade swap with multi-year BTC LockTime refused even if ExpirationSeconds is small.
	swOldLock := baseSwap(now+60*24*3600, 48*3600)
	p3 := &walletBlockPlan{Block: newWalletBlock(69, peer)}
	if err := planCreate(t.Context(), mgr, swOldLock, peer, &znn.Momentum{Timestamp: now}, p3); err == nil ||
		!strings.Contains(err.Error(), "excessive timelock") {
		t.Fatalf("planCreate accepted pre-upgrade excessive LockTime: %v", err)
	}

	// 4. Valid 5-day lock succeeds and emits a long-lock warning on plan.Warnings.
	swFiveDays := baseSwap(now+4*24*3600, 5*24*3600)
	p4 := &walletBlockPlan{Block: newWalletBlock(69, peer)}
	if err := planCreate(t.Context(), mgr, swFiveDays, peer, &znn.Momentum{Timestamp: now}, p4); err != nil {
		t.Fatalf("planCreate refused valid 5-day lock: %v", err)
	}
	warned := false
	for _, w := range p4.Warnings {
		if strings.Contains(w, "longer than the usual 48h") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("5-day lock produced no long-lock warning: %v", p4.Warnings)
	}
}

// Persistent uncertain-create guard: once a wallet create is in flight or its
// reply is uncertain (or handleWalletSent rejects a mismatched block), the
// swap records CreatePendingAt so reloads and Auto Mode cannot issue a second
// lock. Clearing it requires both a clean chain check AND the minimum
// confirmation wait unless the HTLC is already found on chain.
func TestZenonCreatePendingGuardAndCheckPending(t *testing.T) {
	now := time.Now().UTC().Unix()
	self := "z1qq6eg8n43g032hanpsfp02qcdmv7zfj3y2lt5d"
	peer := "z1qqvwzz2xq7q5gwk6uhcddgrpxlfcyzc8rsu82s"
	_, hash, _ := NewSecret()
	htlcID := strings.Repeat("ab", 32)
	var returnHTLC bool
	htlcInContract := true
	tipUnix := now

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "ledger.getFrontierMomentum":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
				"height": 100, "timestamp": tipUnix, "chainIdentifier": 69,
			}})
		case "ledger.getAccountBlocksByPage":
			if !returnHTLC {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
					"list": []any{}, "count": 0, "more": false,
				}})
				return
			}
			peerAddr, _ := znn.ParseAddress(peer)
			callData, _ := znn.PackCreate(peerAddr, now+48*3600, znn.HashTypeSHA256, SecretSize, hash)
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
				"list": []map[string]any{{
					"hash":               htlcID,
					"address":            self,
					"toAddress":          znn.HtlcContractAddress,
					"data":               base64.StdEncoding.EncodeToString(callData),
					"confirmationDetail": map[string]any{"momentumTimestamp": now},
				}},
				"count": 1, "more": false,
			}})
		case "embedded.htlc.getById":
			if !returnHTLC || !htlcInContract {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": 1,
					"error": map[string]any{"code": -32000, "message": "data non existent"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
				"id":             htlcID,
				"timeLocked":     self,
				"hashLocked":     peer,
				"tokenStandard":  znn.ZnnTokenStandard,
				"amount":         "1000000000",
				"expirationTime": now + 48*3600,
				"hashType":       znn.HashTypeSHA256,
				"keyMaxSize":     32,
				"hashLock":       base64.StdEncoding.EncodeToString(hash),
			}})
		case "embedded.token.getByZts":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
				"tokenStandard": znn.ZnnTokenStandard,
				"symbol":        "ZNN",
				"decimals":      8,
			}})
		case "embedded.htlc.getProxyUnlockStatus":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": nil})
		}
	}))
	defer srv.Close()

	st := NewStore(NewMemStorage())
	api := &API{Store: st}
	sw := &Swap{
		ID: "cc00000000000002", Network: "regtest", Role: RoleInitiator, Leg: LegReceive,
		State: StateAwaitingFunding, Key: mustKey(t), SecretHash: hash, AmountSats: 400_000,
		Contract: []byte{0x51}, ContractAddr: regtestDest, DestAddr: regtestDest,
		LockTime: now + 24*3600,
		Zenon: ZenonLeg{
			SelfAddress:       self,
			PeerAddress:       peer,
			AmountDisplay:     "10",
			ExpirationSeconds: 48 * 3600,
		},
	}
	if err := st.Save(sw); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-send claim marks CreatePendingAt + CreatePendingUnsettled, commits
	//    the contract, refuses duplicate claims, and blocks planCreate.
	pendBody, _ := json.Marshal(map[string]any{"id": sw.ID})
	if _, err := handleZenonCreatePending(t.Context(), api, pendBody); err != nil {
		t.Fatalf("handleZenonCreatePending claim: %v", err)
	}
	if _, err := handleZenonCreatePending(t.Context(), api, pendBody); err == nil {
		t.Fatal("handleZenonCreatePending allowed a duplicate pre-send claim")
	}
	loaded, _ := st.Load(sw.ID)
	if loaded.Zenon.CreatePendingAt == nil || !loaded.Zenon.CreatePendingUnsettled {
		t.Fatalf("claim did not persist pending/unsettled: %+v", loaded.Zenon)
	}
	if committed, _ := loaded.ContractCommitted(); !committed {
		t.Fatal("ContractCommitted returned false while CreatePendingAt is set")
	}
	mgr := &Manager{Store: st, Chain: &stubBackend{feeRate: 2}, Znn: znn.New(srv.URL), Network: "regtest"}
	p := &walletBlockPlan{Block: newWalletBlock(69, self)}
	if err := planCreate(t.Context(), mgr, loaded, self, &znn.Momentum{Timestamp: now}, p); err == nil ||
		!strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("planCreate allowed second create while CreatePendingAt is set: %v", err)
	}

	// 1b. While CreatePendingUnsettled is true (e.g. tab reloaded mid-Syrius
	//     prompt), aging 90s must NOT clear the guard (requires 11m unsettled wait).
	checkBody, _ := json.Marshal(map[string]any{
		"id":       sw.ID,
		"settings": map[string]any{"network": "regtest", "znnUrl": srv.URL},
	})
	aged90 := time.Now().UTC().Add(-90 * time.Second)
	loaded.Zenon.CreatePendingAt = &aged90
	if err := st.Save(loaded); err != nil {
		t.Fatal(err)
	}
	resRaw, err := handleZenonCheckPending(t.Context(), api, checkBody)
	if err != nil {
		t.Fatalf("handleZenonCheckPending (unsettled 90s): %v", err)
	}
	res := resRaw.(map[string]any)
	if res["cleared"].(bool) || !res["unsettled"].(bool) || res["waitSeconds"].(int) <= 0 {
		t.Fatalf("unsettled create cleared at 90s after reload: %+v", res)
	}

	// 2. Definite pre-send decline clears the claim cleanly.
	clearBody, _ := json.Marshal(map[string]any{"id": sw.ID, "clearDefiniteNotSent": true})
	if _, err := handleZenonCreatePending(t.Context(), api, clearBody); err != nil {
		t.Fatalf("clearDefiniteNotSent: %v", err)
	}
	afterDecline, _ := st.Load(sw.ID)
	if afterDecline.Zenon.CreatePendingAt != nil || afterDecline.Zenon.CreatePendingUnsettled {
		t.Fatalf("clearDefiniteNotSent did not clear pending state: %+v", afterDecline.Zenon)
	}

	// 3. Real handleWalletSent mismatch (sending valid proposed + signed with a
	//    different signer) MUST run diffSignedBlock, re-stamp CreatePendingAt,
	//    store CreatePendingHash, refuse clearDefiniteNotSent, and NEVER clear
	//    on an empty chain search even hours later.
	if _, err := handleZenonCreatePending(t.Context(), api, pendBody); err != nil {
		t.Fatal(err)
	}
	prop := proposal()
	prop.Address = self
	signedMismatch := signedFrom(prop)
	signedMismatch["address"] = peer // user switched account in Syrius
	mismatchHash := strings.Repeat("cd", 32)
	sentBody, _ := json.Marshal(map[string]any{
		"id":       sw.ID,
		"action":   "create",
		"hash":     mismatchHash,
		"proposed": prop,
		"signed":   signedMismatch,
		"settings": map[string]any{"network": "regtest", "znnUrl": srv.URL},
	})
	if _, err := handleWalletSent(t.Context(), api, sentBody); err == nil ||
		!strings.Contains(err.Error(), "not the one this page built") {
		t.Fatalf("handleWalletSent did not report real signed-block mismatch: %v", err)
	}
	afterMismatch, _ := st.Load(sw.ID)
	if afterMismatch.Zenon.CreatePendingAt == nil || afterMismatch.Zenon.CreatePendingHash != mismatchHash {
		t.Fatalf("mismatch did not persist CreatePendingAt/Hash: %+v", afterMismatch.Zenon)
	}
	if _, err := handleZenonCreatePending(t.Context(), api, clearBody); err == nil {
		t.Fatal("clearDefiniteNotSent cleared a CreatePendingHash")
	}
	wayOld := time.Now().UTC().Add(-2 * time.Hour)
	afterMismatch.Zenon.CreatePendingAt = &wayOld
	if err := st.Save(afterMismatch); err != nil {
		t.Fatal(err)
	}
	resRaw, err = handleZenonCheckPending(t.Context(), api, checkBody)
	if err != nil {
		t.Fatalf("handleZenonCheckPending (with hash): %v", err)
	}
	res = resRaw.(map[string]any)
	if res["cleared"].(bool) || !strings.Contains(res["error"].(string), mismatchHash) {
		t.Fatalf("empty search cleared CreatePendingHash or hid hash: %+v", res)
	}

	// 4. Re-stamping on settlement (70s in Syrius, then uncertain outcome) +
	//    lagging Zenon node rejection + clearing once synced and past wait.
	sw2 := &Swap{
		ID: "cc00000000000003", Network: "regtest", Role: RoleInitiator, Leg: LegReceive,
		State: StateAwaitingFunding, Key: mustKey(t), SecretHash: hash, AmountSats: 400_000,
		Contract: []byte{0x51}, ContractAddr: regtestDest, DestAddr: regtestDest,
		LockTime: now + 24*3600,
		Zenon: ZenonLeg{
			SelfAddress:       self,
			PeerAddress:       peer,
			AmountDisplay:     "10",
			ExpirationSeconds: 48 * 3600,
		},
	}
	if err := st.Save(sw2); err != nil {
		t.Fatal(err)
	}
	pend2Body, _ := json.Marshal(map[string]any{"id": sw2.ID})
	check2Body, _ := json.Marshal(map[string]any{
		"id":       sw2.ID,
		"settings": map[string]any{"network": "regtest", "znnUrl": srv.URL},
	})
	if _, err := handleZenonCreatePending(t.Context(), api, pend2Body); err != nil {
		t.Fatal(err)
	}
	// Simulate 70s spent in Syrius before missing-hash reply arrives and settles.
	s2, _ := st.Load(sw2.ID)
	t70 := time.Now().UTC().Add(-70 * time.Second)
	s2.Zenon.CreatePendingAt = &t70
	_ = st.Save(s2)
	settleBody, _ := json.Marshal(map[string]any{"id": sw2.ID, "settle": true, "unsettled": false})
	if _, err := handleZenonCreatePending(t.Context(), api, settleBody); err != nil {
		t.Fatalf("settle re-stamp: %v", err)
	}
	resRaw, err = handleZenonCheckPending(t.Context(), api, check2Body)
	if err != nil {
		t.Fatalf("immediate check after settle: %v", err)
	}
	res = resRaw.(map[string]any)
	if res["cleared"].(bool) || res["waitSeconds"].(int) <= 0 {
		t.Fatalf("re-stamped settle cleared immediately: %+v", res)
	}
	// Now age past 60s, but point at a lagging node 14 minutes behind -> MUST NOT clear.
	s2, _ = st.Load(sw2.ID)
	old65 := time.Now().UTC().Add(-(createPendingMinWait + 5*time.Second))
	s2.Zenon.CreatePendingAt = &old65
	_ = st.Save(s2)
	tipUnix = now - 14*60
	resRaw, err = handleZenonCheckPending(t.Context(), api, check2Body)
	if err != nil {
		t.Fatalf("lagging node check: %v", err)
	}
	res = resRaw.(map[string]any)
	if res["cleared"].(bool) || !strings.Contains(res["error"].(string), "behind") {
		t.Fatalf("lagging node cleared pending create: %+v", res)
	}
	// Once node catches up to current time, empty check clears cleanly.
	tipUnix = now
	resRaw, err = handleZenonCheckPending(t.Context(), api, check2Body)
	if err != nil {
		t.Fatalf("synced aged check: %v", err)
	}
	res = resRaw.(map[string]any)
	if res["found"].(bool) || !res["cleared"].(bool) {
		t.Fatalf("synced aged empty check did not clear guard: %+v", res)
	}

	// 5. Unadopted candidate on chain returns {found: true, cleared: false} and
	//    keeps CreatePendingAt set; once in contract, adopts it and refuses any
	//    subsequent handleZenonCreatePending claim.
	if _, err := handleZenonCreatePending(t.Context(), api, pend2Body); err != nil {
		t.Fatal(err)
	}
	returnHTLC = true
	htlcInContract = false
	resRaw, err = handleZenonCheckPending(t.Context(), api, check2Body)
	if err != nil {
		t.Fatalf("unadopted candidate returned raw error: %v", err)
	}
	res = resRaw.(map[string]any)
	if !res["found"].(bool) || res["cleared"].(bool) {
		t.Fatalf("unadopted candidate did not report found=true cleared=false: %+v", res)
	}
	stillP2, _ := st.Load(sw2.ID)
	if stillP2.Zenon.CreatePendingAt == nil {
		t.Fatal("unadopted candidate cleared CreatePendingAt")
	}

	htlcInContract = true
	resRaw, err = handleZenonCheckPending(t.Context(), api, check2Body)
	if err != nil {
		t.Fatalf("handleZenonCheckPending (found): %v", err)
	}
	res = resRaw.(map[string]any)
	if !res["found"].(bool) || !res["cleared"].(bool) {
		t.Fatalf("found HTLC was not adopted: %+v", res)
	}
	adopted, _ := st.Load(sw2.ID)
	if adopted.Zenon.HtlcID != htlcID || adopted.Zenon.CreatePendingAt != nil {
		t.Fatalf("adopted swap state wrong: htlcId=%q pending=%v", adopted.Zenon.HtlcID, adopted.Zenon.CreatePendingAt)
	}
	if _, err := handleZenonCreatePending(t.Context(), api, pend2Body); err == nil {
		t.Fatal("handleZenonCreatePending accepted claim when HtlcID is already set")
	}
}
