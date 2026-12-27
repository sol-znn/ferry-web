package znn

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Finding the preimage when the account that unlocked is not the account being
// paid.
//
// That is the normal shape here, not an edge case: htlc.Unlock may be called by
// anyone and pays hashLocked regardless, which is what lets this app settle a
// Zenon leg from a wallet that holds nothing. A search that assumes the payee
// unlocked finds nothing, and the swap it fails is one that actually completed.

const (
	payee     = "z1qqvwzz2xq7q5gwk6uhcddgrpxlfcyzc8rsu82s"
	stranger  = "z1qq9n7fpaqd8lpcljandzmx4xtku9w4ftwyg0mq"
	unlockTxn = "fb40ddd0fa18c73c9cd92e3f64a894bb25490138af6c7d35c8d31b5e4ceedfeb"
)

// unlockData is an htlc.Unlock as the contract encodes it: a method id, the
// HTLC id, then the preimage among the padding.
func unlockData(preimage []byte) string {
	data := []byte{0xd3, 0x37, 0x91, 0xd3}
	data = append(data, make([]byte, 32)...) // the id
	data = append(data, make([]byte, 32)...) // the bytes offset
	data = append(data, preimage...)
	return base64.StdEncoding.EncodeToString(data)
}

// htlcChain is a node serving one settled unlock: the contract's receive of it,
// with the payout to the payee hanging off it as a descendant, and the caller's
// own transaction reachable by hash.
type htlcChain struct {
	// caller is the address that signed the unlock.
	caller string
	// paid is the address the contract paid.
	paid string
	// preimage is what the caller's transaction carries.
	preimage []byte
	// payeeSends is what the payee's own chain holds. Empty is the interesting
	// case: they were paid and never called anything.
	payeeSends []*AccountBlock
}

func (h htlcChain) serve(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "ledger.getAccountBlocksByPage":
			addr, _ := req.Params[0].(string)
			if strings.EqualFold(addr, HtlcContractAddress) {
				reply(map[string]any{"count": 1, "more": false, "list": []*AccountBlock{{
					Hash:          "contract-receive",
					Address:       HtlcContractAddress,
					BlockType:     5,
					FromBlockHash: unlockTxn,
					DescendantBlocks: []*AccountBlock{
						{Hash: "payout", Address: HtlcContractAddress, ToAddress: h.paid, BlockType: 4},
					},
				}}})
				return
			}
			reply(map[string]any{"count": len(h.payeeSends), "more": false, "list": h.payeeSends})
		case "ledger.getAccountBlockByHash":
			hash, _ := req.Params[0].(string)
			if hash == unlockTxn {
				reply(&AccountBlock{
					Hash: unlockTxn, Address: h.caller,
					ToAddress: HtlcContractAddress, BlockType: 2,
					Data: unlockData(h.preimage),
				})
				return
			}
			reply(nil)
		default:
			reply(nil)
		}
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL)
}

func secretAndHash() ([]byte, []byte) {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i + 1)
	}
	sum := sha256.Sum256(secret)
	return secret, sum[:]
}

// The case the address search cannot see: a stranger unlocked, the payee's own
// chain is empty, and the preimage is nonetheless public.
func TestFindPreimageWhenAStrangerUnlocked(t *testing.T) {
	secret, hash := secretAndHash()
	c := htlcChain{caller: stranger, paid: payee, preimage: secret}.serve(t)

	got, err := c.FindPreimage(t.Context(), payee, hash, 2, 10)
	if err != nil {
		t.Fatalf("the preimage of a settled unlock was not found: %v", err)
	}
	if string(got) != string(secret) {
		t.Errorf("found %x, want %x", got, secret)
	}
}

// The fast path still works, and is still preferred: when the payee did call
// the unlock themselves, their own chain answers without walking the contract.
func TestFindPreimageWhenThePayeeUnlockedThemselves(t *testing.T) {
	secret, hash := secretAndHash()
	own := &AccountBlock{
		Hash: "own", Address: payee, ToAddress: HtlcContractAddress,
		BlockType: 2, Data: unlockData(secret),
	}
	c := htlcChain{caller: payee, paid: payee, preimage: secret, payeeSends: []*AccountBlock{own}}.serve(t)

	got, err := c.FindPreimage(t.Context(), payee, hash, 2, 10)
	if err != nil {
		t.Fatalf("the payee's own unlock was not found: %v", err)
	}
	if string(got) != string(secret) {
		t.Errorf("found %x, want %x", got, secret)
	}
}

// An unlock that settles somebody else's HTLC is not this swap's news. The
// hash is what decides, not the shape.
func TestFindPreimageIgnoresAnUnlockOfAnotherSwap(t *testing.T) {
	_, hash := secretAndHash()
	other := make([]byte, 32) // a different secret entirely
	c := htlcChain{caller: stranger, paid: payee, preimage: other}.serve(t)

	if _, err := c.FindPreimage(t.Context(), payee, hash, 2, 10); err == nil {
		t.Fatal("a preimage belonging to another swap was accepted as this one's")
	}
}

// A payout to somebody else is not a candidate at all, so the caller's block is
// never even fetched for it.
func TestFindPreimageIgnoresAnUnlockPayingSomebodyElse(t *testing.T) {
	secret, hash := secretAndHash()
	c := htlcChain{caller: stranger, paid: stranger, preimage: secret}.serve(t)

	if _, err := c.FindPreimage(t.Context(), payee, hash, 2, 10); err == nil {
		t.Fatal("an unlock paying a different address was reported as this swap's")
	}
}

// The uncooperative counterparty, which is the case this has to survive.
//
// A swap can reach the point of needing this preimage without either browser
// ever having recorded the other side's Zenon address: it is not required to
// create a swap, and by the time it is wanted the party who could supply it is
// the party who has stopped answering. Refusing to search without it made a
// counterparty going quiet into a lost swap -- and it was never needed, only
// convenient. The preimage identifies itself by hashing, so the contract's own
// chain can be walked with no address at all; what is lost is a filter that
// skips candidates, not the ability to find the answer.
func TestFindPreimageWithNoAddressToSearch(t *testing.T) {
	secret, hash := secretAndHash()
	c := htlcChain{caller: stranger, paid: payee, preimage: secret}.serve(t)

	got, err := c.FindPreimage(t.Context(), "", hash, 2, 10)
	if err != nil {
		t.Fatalf("a public preimage was not found without a payee address: %v", err)
	}
	if string(got) != string(secret) {
		t.Errorf("found %x, want %x", got, secret)
	}
}

// Not finding one is still not finding one. The unfiltered walk must not start
// accepting whatever it comes across -- the hash is what identifies the answer,
// and a chain that does not contain this swap's unlock has to say so.
func TestFindPreimageWithNoAddressStillRefusesAStranger(t *testing.T) {
	secret, _ := secretAndHash()
	// A chain carrying somebody else's unlock: a real preimage, a real payout,
	// and nothing to do with this swap.
	c := htlcChain{caller: stranger, paid: payee, preimage: secret}.serve(t)

	other := make([]byte, 32)
	for i := range other {
		other[i] = byte(200 - i)
	}
	sum := sha256.Sum256(other)

	if got, err := c.FindPreimage(t.Context(), "", sum[:], 2, 10); err == nil {
		t.Fatalf("another swap's unlock was accepted as this one's preimage: %x", got)
	}
}

// go-zenon's ledger.getAccountBlocksByPage returns List and Count and never
// sets More=true. A real unlock buried behind a full page of noise calls (e.g.
// 50 cheap failed Unlock calls) MUST still be found across subsequent pages,
// and hitting maxPages while older blocks remain must return
// ErrPreimageSearchTruncated instead of pretending nothing was unlocked.
func TestFindPreimagePagesPastFalseMoreAndReportsTruncation(t *testing.T) {
	secret, hash := secretAndHash()

	// Build 12 contract blocks newest-first (heights 12 down to 1):
	// blocks 0..9 are noise on page 0..1 (pageSize=5), block 10 (height 2, page 2)
	// is the real unlock, block 11 (height 1) is an older create at timestamp 1000.
	const total = 12
	contractBlocks := make([]*AccountBlock, total)
	for i := range total {
		ts := int64(2000 - i*50)
		b := &AccountBlock{
			Hash:          fmt.Sprintf("recv-%d", i),
			Address:       HtlcContractAddress,
			Height:        uint64(total - i),
			BlockType:     5,
			FromBlockHash: fmt.Sprintf("noise-%d", i),
			ConfirmationDetail: &struct {
				MomentumHeight    uint64 `json:"momentumHeight"`
				MomentumTimestamp int64  `json:"momentumTimestamp"`
			}{MomentumHeight: uint64(total - i), MomentumTimestamp: ts},
		}
		if i == 10 {
			b.FromBlockHash = unlockTxn
			b.DescendantBlocks = []*AccountBlock{
				{Hash: "payout", Address: HtlcContractAddress, ToAddress: payee, BlockType: 4},
			}
		}
		contractBlocks[i] = b
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "ledger.getAccountBlocksByPage":
			addr, _ := req.Params[0].(string)
			page := int(req.Params[1].(float64))
			size := int(req.Params[2].(float64))
			if !strings.EqualFold(addr, HtlcContractAddress) {
				reply(map[string]any{"count": 0, "more": false, "list": []*AccountBlock{}})
				return
			}
			start := page * size
			if start >= len(contractBlocks) {
				reply(map[string]any{"count": len(contractBlocks), "more": false, "list": []*AccountBlock{}})
				return
			}
			end := min(start+size, len(contractBlocks))
			// Explicitly match go-zenon: more is ALWAYS false.
			reply(map[string]any{"count": len(contractBlocks), "more": false, "list": contractBlocks[start:end]})
		case "ledger.getAccountBlockByHash":
			h, _ := req.Params[0].(string)
			if h == unlockTxn {
				reply(&AccountBlock{
					Hash: unlockTxn, Address: stranger, ToAddress: HtlcContractAddress,
					BlockType: 2, Data: unlockData(secret),
				})
				return
			}
			reply(nil)
		default:
			reply(nil)
		}
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL)

	// With 3 pages of 5, the unlock on page 2 must be found even though more=false.
	got, err := c.FindPreimageSince(t.Context(), payee, hash, 1400, 3, 5)
	if err != nil {
		t.Fatalf("unlock buried past page 0 was missed when more=false: %v", err)
	}
	if string(got) != string(secret) {
		t.Fatalf("got %x, want %x", got, secret)
	}

	// With only 2 pages of 5 (10 blocks) and sinceMomentumUnix=1400 (older than
	// page 1's oldest block at 1550), the search must report truncation rather
	// than "not unlocked yet".
	_, err = c.FindPreimageSince(t.Context(), payee, hash, 1400, 2, 5)
	if !errors.Is(err, ErrPreimageSearchTruncated) {
		t.Fatalf("expected ErrPreimageSearchTruncated, got %v", err)
	}

	// If sinceMomentumUnix=1600 was reached on page 1 (oldest block 1550 < 1600),
	// stopping is NOT truncation.
	_, err = c.FindPreimageSince(t.Context(), payee, hash, 1600, 2, 5)
	if !errors.Is(err, ErrPreimageNotFound) || errors.Is(err, ErrPreimageSearchTruncated) {
		t.Fatalf("expected clean ErrPreimageNotFound after reaching anchor, got %v", err)
	}

	// Unconfirmed tip blocks (nil ConfirmationDetail) must not prematurely
	// trigger the anchor cutoff, and an exact-multiple chain (count == pageSize)
	// must stop cleanly on page 0 without reporting truncation.
	contractBlocks[0].ConfirmationDetail = nil
	got, err = c.FindPreimageSince(t.Context(), payee, hash, 1400, 3, 5)
	if err != nil || string(got) != string(secret) {
		t.Fatalf("unconfirmed tip block broke anchored search: got %x (%v)", got, err)
	}
	exactList := &AccountBlockList{List: contractBlocks[:5], Count: 5, More: false}
	if hasMorePages(exactList, 0, 5) {
		t.Fatal("hasMorePages returned true for an exact-multiple single page (count == pageSize)")
	}
}

// FindHtlcCreates must also continue past page 0 when go-zenon sets more=false.
func TestFindHtlcCreatesPagesPastFalseMore(t *testing.T) {
	_, hash := secretAndHash()
	blocks := make([]*AccountBlock, 8)
	for i := range blocks {
		blocks[i] = &AccountBlock{
			Hash: fmt.Sprintf("tx-%d", i), Address: payee, Height: uint64(8 - i),
			ToAddress: HtlcContractAddress, Data: base64.StdEncoding.EncodeToString(make([]byte, 64)),
		}
	}
	blocks[6].Data = base64.StdEncoding.EncodeToString(createData(hash))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		page := int(req.Params[1].(float64))
		size := int(req.Params[2].(float64))
		start := page * size
		end := min(start+size, len(blocks))
		var slice []*AccountBlock
		if start < len(blocks) {
			slice = blocks[start:end]
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": req.ID,
			"result": map[string]any{"count": len(blocks), "more": false, "list": slice},
		})
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL)

	got, err := c.FindHtlcCreates(t.Context(), payee, hash, 3, 3)
	if err != nil {
		t.Fatalf("FindHtlcCreates: %v", err)
	}
	if len(got) != 1 || got[0].ID != "tx-6" {
		t.Fatalf("got %+v, want [tx-6] from page 2", got)
	}
}
