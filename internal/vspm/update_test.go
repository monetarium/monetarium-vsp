// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package vspm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/decred/slog"
	"github.com/jrick/wsrpc/v2"
	mondtypes "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-vsp/database"
	"github.com/monetarium/monetarium-vsp/internal/config"
	"github.com/monetarium/monetarium-vsp/rpc"
)

const (
	testTicketHash     = "ticket"
	testFeeHash        = "fee"
	testFeeHex         = "feehex"
	testPurchaseHeight = 1000
)

var (
	errConnLost = errors.New("websocket: close 1006 (abnormal closure)")
	errRejected = &wsrpc.Error{Code: -1, Message: "rejected transaction fee: transaction def in the pool already spends the same coins"}
	errNoTxInfo = &wsrpc.Error{Code: rpc.ErrNoTxInfo, Message: "No information available about transaction"}
	errNoIndex  = &wsrpc.Error{Code: -32603, Message: "transaction index: index not synced"}
	errDup      = &wsrpc.Error{Code: rpc.ErrRPCDuplicateTx, Message: "rejected transaction fee: already have transaction fee"}
)

// testMond is a mond with only the behavior needed to process fees.
type testMond struct {
	syncing bool
	height  int64
	live    bool

	// txs holds the confirmations of all known transactions.
	txs map[string]int64
	// lookupErrs holds errors returned when looking up a transaction.
	lookupErrs map[string]error
	// sendErr is returned when sending a transaction. If it is nil, the fee tx
	// becomes known.
	sendErr error
	sent    []string
	// onLookup is called before each transaction lookup.
	onLookup func()
}

func (m *testMond) String() string { return "test" }

func (m *testMond) Call(_ context.Context, method string, res any, args ...any) error {
	switch method {
	case "getblockchaininfo":
		res.(*mondtypes.GetBlockChainInfoResult).InitialBlockDownload = m.syncing
	case "getblockcount":
		*res.(*int64) = m.height
	case "existslivetickets":
		*res.(*string) = "00"
		if m.live {
			*res.(*string) = "01"
		}
	case "getrawtransaction":
		if m.onLookup != nil {
			m.onLookup()
		}
		hash := args[0].(string)
		if err := m.lookupErrs[hash]; err != nil {
			return err
		}
		confs, ok := m.txs[hash]
		if !ok {
			return errNoTxInfo
		}
		res.(*mondtypes.TxRawResult).Confirmations = confs
	case "sendrawtransaction":
		m.sent = append(m.sent, args[0].(string))
		if m.sendErr != nil {
			return m.sendErr
		}
		m.txs[testFeeHash] = 0
	default:
		return fmt.Errorf("unexpected method %s", method)
	}
	return nil
}

// newTestVspm returns a Vspm with a database which contains one confirmed ticket
// with the provided fee status.
func newTestVspm(t *testing.T, status database.FeeStatus) *Vspm {
	t.Helper()

	dbFile := filepath.Join(t.TempDir(), "test.db")
	if err := database.CreateNew(dbFile, "feexpub"); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open(dbFile, slog.Disabled, 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(false) })

	err = db.InsertNewTicket(database.Ticket{
		Hash:           testTicketHash,
		PurchaseHeight: testPurchaseHeight,
		Confirmed:      true,
		FeeTxHash:      testFeeHash,
		FeeTxHex:       testFeeHex,
		FeeTxStatus:    status,
	})
	if err != nil {
		t.Fatal(err)
	}

	return &Vspm{network: &config.MainNet, log: slog.Disabled, db: db}
}

func getTestTicket(t *testing.T, v *Vspm) database.Ticket {
	t.Helper()
	ticket, found, err := v.db.GetTicketByHash(testTicketHash)
	if err != nil || !found {
		t.Fatalf("could not get ticket: found=%t, err=%v", found, err)
	}
	return ticket
}

func TestBroadcastFees(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		sendErr error
		want    database.FeeStatus
	}{
		"accepted":        {nil, database.FeeBroadcast},
		"already known":   {errDup, database.FeeBroadcast},
		"rejected":        {errRejected, database.FeeError},
		"connection lost": {errConnLost, database.FeeReceieved},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v := newTestVspm(t, database.FeeReceieved)
			mond := &testMond{sendErr: test.sendErr, txs: make(map[string]int64)}

			v.broadcastFees(t.Context(), &rpc.MondRPC{Caller: mond})

			if got := getTestTicket(t, v).FeeTxStatus; got != test.want {
				t.Fatalf("expected status %q, got %q", test.want, got)
			}
		})
	}
}

func TestConfirmFee(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		txs        map[string]int64
		lookupErrs map[string]error
		sendErr    error
		want       database.FeeStatus
		wantSent   bool
	}{
		"confirmed": {
			txs:  map[string]int64{testFeeHash: requiredConfs, testTicketHash: 100},
			want: database.FeeConfirmed,
		},
		"not enough confirmations": {
			txs:  map[string]int64{testFeeHash: requiredConfs - 1, testTicketHash: 100},
			want: database.FeeBroadcast,
		},
		"connection lost": {
			lookupErrs: map[string]error{testFeeHash: errConnLost},
			want:       database.FeeBroadcast,
		},
		"tx index behind": {
			lookupErrs: map[string]error{testFeeHash: errNoIndex},
			want:       database.FeeBroadcast,
		},
		"connection lost before ticket lookup": {
			txs:        map[string]int64{testFeeHash: requiredConfs},
			lookupErrs: map[string]error{testTicketHash: errConnLost},
			want:       database.FeeBroadcast,
		},
		"unknown, accepted again": {
			want:     database.FeeBroadcast,
			wantSent: true,
		},
		"unknown, rejected": {
			sendErr:  errRejected,
			want:     database.FeeError,
			wantSent: true,
		},
		"unknown, connection lost when sending": {
			sendErr:  errConnLost,
			want:     database.FeeBroadcast,
			wantSent: true,
		},
		"unknown, reported as duplicate but still unknown": {
			sendErr:  errDup,
			want:     database.FeeError,
			wantSent: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v := newTestVspm(t, database.FeeBroadcast)
			mond := &testMond{txs: test.txs, lookupErrs: test.lookupErrs, sendErr: test.sendErr}
			if mond.txs == nil {
				mond.txs = make(map[string]int64)
			}

			ticket := getTestTicket(t, v)
			rawTicket := v.confirmFee(&rpc.MondRPC{Caller: mond}, &ticket)

			got := getTestTicket(t, v)
			if got.FeeTxStatus != test.want {
				t.Fatalf("expected status %q, got %q", test.want, got.FeeTxStatus)
			}
			confirmed := test.want == database.FeeConfirmed
			if (rawTicket != nil) != confirmed {
				t.Fatalf("expected ticket returned=%t, got %v", confirmed, rawTicket)
			}
			if (got.FeeTxHex == "") != confirmed {
				t.Fatalf("expected fee tx hex removed=%t, got %q", confirmed, got.FeeTxHex)
			}
			if (len(mond.sent) == 1 && mond.sent[0] == testFeeHex) != test.wantSent {
				t.Fatalf("expected fee tx sent=%t, got %q", test.wantSent, mond.sent)
			}
		})
	}
}

func TestRecoverFees(t *testing.T) {
	t.Parallel()

	maturityHeight := testPurchaseHeight + int64(config.MainNet.TicketMaturity)
	expiryHeight := maturityHeight + int64(config.MainNet.TicketExpiry)
	mined := map[string]int64{testFeeHash: 1}

	tests := map[string]struct {
		mond testMond
		want database.FeeStatus
	}{
		"mined, ticket immature": {
			mond: testMond{txs: mined, height: maturityHeight - 1},
			want: database.FeeBroadcast,
		},
		"mined, ticket live": {
			mond: testMond{txs: mined, height: expiryHeight, live: true},
			want: database.FeeBroadcast,
		},
		"mined, ticket missed": {
			mond: testMond{txs: mined, height: maturityHeight},
			want: database.FeeError,
		},
		"mined, ticket too old": {
			mond: testMond{txs: mined, height: expiryHeight + 1, live: true},
			want: database.FeeError,
		},
		"unknown": {
			mond: testMond{height: maturityHeight - 1},
			want: database.FeeError,
		},
		"connection lost": {
			mond: testMond{height: maturityHeight - 1, lookupErrs: map[string]error{testFeeHash: errConnLost}},
			want: database.FeeError,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v := newTestVspm(t, database.FeeError)

			v.recoverFees(t.Context(), &rpc.MondRPC{Caller: &test.mond})

			if got := getTestTicket(t, v).FeeTxStatus; got != test.want {
				t.Fatalf("expected status %q, got %q", test.want, got)
			}
			if len(test.mond.sent) != 0 {
				t.Fatalf("expected no tx to be sent, got %q", test.mond.sent)
			}
		})
	}
}

// TestRecoverFeesReplaced ensures that recovering an old fee tx does not
// replace a new one which is received at the same time.
func TestRecoverFeesReplaced(t *testing.T) {
	t.Parallel()

	v := newTestVspm(t, database.FeeError)
	mond := &testMond{
		txs:    map[string]int64{testFeeHash: 1},
		height: testPurchaseHeight,
		onLookup: func() {
			ticket := getTestTicket(t, v)
			ticket.FeeTxHash = "new fee"
			ticket.FeeTxStatus = database.FeeReceieved
			if err := v.db.UpdateTicket(ticket); err != nil {
				t.Fatal(err)
			}
		},
	}

	v.recoverFees(t.Context(), &rpc.MondRPC{Caller: mond})

	got := getTestTicket(t, v)
	if got.FeeTxHash != "new fee" || got.FeeTxStatus != database.FeeReceieved {
		t.Fatalf("new fee tx was overwritten: hash=%q, status=%q", got.FeeTxHash, got.FeeTxStatus)
	}
}

// TestUpdateUnconfirmedFeeReceived ensures that confirming a ticket does not
// remove a fee tx which is received at the same time.
func TestUpdateUnconfirmedFeeReceived(t *testing.T) {
	t.Parallel()

	v := newTestVspm(t, database.NoFee)
	ticket := getTestTicket(t, v)
	ticket.Confirmed = false
	ticket.FeeTxHash = ""
	if err := v.db.UpdateTicket(ticket); err != nil {
		t.Fatal(err)
	}

	mond := &testMond{
		txs: map[string]int64{testTicketHash: requiredConfs},
		onLookup: func() {
			ticket.FeeTxHash = testFeeHash
			ticket.FeeTxStatus = database.FeeReceieved
			if err := v.db.UpdateTicket(ticket); err != nil {
				t.Fatal(err)
			}
		},
	}

	v.updateUnconfirmed(t.Context(), &rpc.MondRPC{Caller: mond})

	got := getTestTicket(t, v)
	if !got.Confirmed || got.FeeTxHash != testFeeHash || got.FeeTxStatus != database.FeeReceieved {
		t.Fatalf("expected confirmed ticket with received fee, got confirmed=%t, hash=%q, status=%q",
			got.Confirmed, got.FeeTxHash, got.FeeTxStatus)
	}
}

// TestUpdateUnconfirmedUnknown ensures that an unconfirmed ticket which is
// unknown to mond is removed only some time after its fee expired, and that its
// alternate signing address is kept as long as the ticket.
func TestUpdateUnconfirmedUnknown(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lookupErr error
		status    database.FeeStatus
		expired   time.Duration
		wantKept  bool
	}{
		"fee received, not expired":  {errNoTxInfo, database.FeeReceieved, -time.Hour, true},
		"fee received, just expired": {errNoTxInfo, database.FeeReceieved, time.Hour, true},
		"fee received, almost old":   {errNoTxInfo, database.FeeReceieved, unknownTicketRetention - time.Hour, true},
		"fee received, old":          {errNoTxInfo, database.FeeReceieved, unknownTicketRetention + time.Hour, false},
		"no fee, just expired":       {errNoTxInfo, database.NoFee, time.Hour, true},
		"no fee, old":                {errNoTxInfo, database.NoFee, unknownTicketRetention + time.Hour, false},
		"connection lost, old":       {errConnLost, database.FeeReceieved, unknownTicketRetention + time.Hour, true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v := newTestVspm(t, test.status)
			ticket := getTestTicket(t, v)
			ticket.Confirmed = false
			ticket.FeeExpiration = time.Now().Add(-test.expired).Unix()
			if err := v.db.UpdateTicket(ticket); err != nil {
				t.Fatal(err)
			}
			err := v.db.InsertAltSignAddr(testTicketHash, &database.AltSignAddrData{
				AltSignAddr: "addr", Req: "req", ReqSig: "reqsig", Resp: "resp", RespSig: "respsig",
			})
			if err != nil {
				t.Fatal(err)
			}

			mond := &testMond{lookupErrs: map[string]error{testTicketHash: test.lookupErr}}
			v.updateUnconfirmed(t.Context(), &rpc.MondRPC{Caller: mond})

			got, found, err := v.db.GetTicketByHash(testTicketHash)
			if err != nil {
				t.Fatal(err)
			}
			if found != test.wantKept {
				t.Fatalf("expected ticket kept=%t, got %t", test.wantKept, found)
			}
			if found && (got.FeeTxHex != testFeeHex || got.FeeTxStatus != test.status) {
				t.Fatalf("fee tx changed: hex=%q, status=%q", got.FeeTxHex, got.FeeTxStatus)
			}
			altSignAddr, err := v.db.AltSignAddrData(testTicketHash)
			if err != nil {
				t.Fatal(err)
			}
			if (altSignAddr != nil) != test.wantKept {
				t.Fatalf("expected alternate signing address kept=%t, got %v", test.wantKept, altSignAddr)
			}
		})
	}
}

// TestUpdateWhileSyncing ensures that a fee is not given up while mond is syncing.
func TestUpdateWhileSyncing(t *testing.T) {
	t.Parallel()

	for _, syncing := range []bool{true, false} {
		t.Run(fmt.Sprintf("syncing=%t", syncing), func(t *testing.T) {
			t.Parallel()

			v := newTestVspm(t, database.FeeReceieved)
			mond := &testMond{syncing: syncing, sendErr: errRejected}

			v.updateTickets(t.Context(), &rpc.MondRPC{Caller: mond})

			want := database.FeeError
			if syncing {
				want = database.FeeReceieved
			}
			if got := getTestTicket(t, v).FeeTxStatus; got != want {
				t.Fatalf("expected status %q, got %q", want, got)
			}
		})
	}
}
