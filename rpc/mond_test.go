// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpc

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/jrick/wsrpc/v2"
	"github.com/monetarium/monetarium-node/wire"
)

// fakeCaller answers each RPC method with a fixed error and records the first
// argument it was called with.
type fakeCaller struct {
	errs map[string]error
	args map[string]any
}

func (f *fakeCaller) String() string { return "fake" }

func (f *fakeCaller) Call(_ context.Context, method string, _ any, args ...any) error {
	f.args[method] = args[0]
	return f.errs[method]
}

func TestSendRawTransaction(t *testing.T) {
	tx := wire.NewMsgTx()
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(&wire.TxOut{Value: 1})
	txBytes, err := tx.Bytes()
	if err != nil {
		t.Fatal(err)
	}

	rejected := func(reason string) error {
		return &wsrpc.Error{Code: -1, Message: "rejected transaction abc: " + reason}
	}
	orphan := rejected("orphan transaction abc references output def:0 of unknown or fully-spent transaction")
	connLost := errors.New("websocket: close 1006 (abnormal closure)")

	tests := map[string]struct {
		sendErr, lookupErr      error
		wantErr, wantTxRejected bool
	}{
		"accepted": {},
		"already known": {
			sendErr: &wsrpc.Error{Code: ErrRPCDuplicateTx, Message: "rejected transaction abc: already have transaction abc"},
		},
		"orphan, but mined": {
			sendErr: orphan,
		},
		"orphan, not known": {
			sendErr:        orphan,
			lookupErr:      &wsrpc.Error{Code: ErrNoTxInfo, Message: "No information available about transaction"},
			wantErr:        true,
			wantTxRejected: true,
		},
		"orphan, lookup gets no answer": {
			sendErr:   orphan,
			lookupErr: connLost,
			wantErr:   true,
		},
		"orphan, tx index behind": {
			sendErr:   orphan,
			lookupErr: &wsrpc.Error{Code: -32603, Message: "transaction index: index not synced"},
			wantErr:   true,
		},
		"double spend": {
			sendErr:        rejected("transaction def in the pool already spends the same coins"),
			wantErr:        true,
			wantTxRejected: true,
		},
		"not decodable": {
			sendErr:        &wsrpc.Error{Code: -22, Message: "Could not decode Tx: EOF"},
			wantErr:        true,
			wantTxRejected: true,
		},
		"node failure": {
			sendErr: &wsrpc.Error{Code: -22, Message: "rejected: failed to process transaction abc: database is not open"},
			wantErr: true,
		},
		"connection lost": {
			sendErr: connLost,
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			caller := &fakeCaller{
				errs: map[string]error{
					"sendrawtransaction": test.sendErr,
					"getrawtransaction":  test.lookupErr,
				},
				args: make(map[string]any),
			}
			client := &MondRPC{caller}

			err := client.SendRawTransaction(hex.EncodeToString(txBytes))
			if (err != nil) != test.wantErr {
				t.Fatalf("expected error=%t, got: %v", test.wantErr, err)
			}
			if got := IsTxRejected(err); got != test.wantTxRejected {
				t.Fatalf("expected IsTxRejected=%t, got %t for: %v", test.wantTxRejected, got, err)
			}

			// Any lookup must be by transaction hash.
			lookup, ok := caller.args["getrawtransaction"]
			if ok && lookup != tx.TxHash().String() {
				t.Fatalf("expected lookup of tx hash %s, got %v", tx.TxHash(), lookup)
			}
		})
	}
}
