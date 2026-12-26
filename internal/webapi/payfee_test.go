// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package webapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jrick/wsrpc/v2"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrutil"
	mondtypes "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-vsp/database"
	"github.com/monetarium/monetarium-vsp/internal/config"
	"github.com/monetarium/monetarium-vsp/rpc"
	"github.com/monetarium/monetarium-vsp/types"
)

// payFeeMond is a mond which knows one ticket and answers sendrawtransaction
// with a fixed error.
type payFeeMond struct {
	ticketHex string
	sendErr   error
	// onLookup and onSend are called before answering.
	onLookup, onSend func()
}

func (m *payFeeMond) String() string { return "test" }

func (m *payFeeMond) Call(_ context.Context, method string, res any, _ ...any) error {
	switch method {
	case "getrawtransaction":
		if m.onLookup != nil {
			m.onLookup()
		}
		res.(*mondtypes.TxRawResult).Hex = m.ticketHex
		return nil
	case "sendrawtransaction":
		if m.onSend != nil {
			m.onSend()
		}
		return m.sendErr
	}
	return fmt.Errorf("unexpected method %s", method)
}

func txHex(t *testing.T, version uint16, script []byte) (string, string) {
	t.Helper()
	tx := wire.NewMsgTx()
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: [32]byte{1}}, 2e8, nil))
	tx.AddTxOut(&wire.TxOut{Value: 1e8, Version: version, PkScript: script})
	b, err := tx.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b), tx.TxHash().String()
}

func TestPayFeeBroadcast(t *testing.T) {
	connLost := errors.New("websocket: close 1006 (abnormal closure)")
	rejected := &wsrpc.Error{Code: -1, Message: "rejected transaction abc: transaction def in the pool already spends the same coins"}

	tests := map[string]struct {
		sendErr error
		// While the ticket is looked up or the fee tx is sent, the fee tx status
		// changes to this.
		duringLookup, duringSend database.FeeStatus

		wantErrCode types.ErrorCode
		wantStatus  database.FeeStatus
		wantOldFee  bool
	}{
		"accepted": {
			wantStatus: database.FeeBroadcast,
		},
		"rejected": {
			sendErr:     rejected,
			wantErrCode: types.ErrCannotBroadcastFee,
			wantStatus:  database.FeeError,
		},
		"connection lost": {
			sendErr:    connLost,
			wantStatus: database.FeeReceieved,
		},
		"rejected, but accepted meanwhile": {
			sendErr:    rejected,
			duringSend: database.FeeBroadcast,
			wantStatus: database.FeeBroadcast,
		},
		"old fee recovered meanwhile": {
			duringLookup: database.FeeBroadcast,
			wantErrCode:  types.ErrFeeAlreadyReceived,
			wantStatus:   database.FeeBroadcast,
			wantOldFee:   true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Voting key, and a ticket which can be voted with it.
			wif, err := dcrutil.NewWIF(randBytes(32), config.MainNet.PrivateKeyID, dcrec.STEcdsaSecp256k1)
			if err != nil {
				t.Fatal(err)
			}
			addr, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(stdaddr.Hash160(wif.PubKey()), api.cfg.Network)
			if err != nil {
				t.Fatal(err)
			}
			votingVer, votingScript := addr.VotingRightsScript()
			ticketHex, _ := txHex(t, votingVer, votingScript)

			// The same key can be used to receive the fee.
			feeVer, feeScript := addr.PaymentScript()
			feeHex, feeHash := txHex(t, feeVer, feeScript)

			ticket := database.Ticket{
				Hash:          randString(64, hexCharset),
				FeeAddress:    addr.String(),
				FeeAmount:     1e8,
				FeeExpiration: time.Now().Add(time.Hour).Unix(),
				Confirmed:     true,
				FeeTxHash:     "old fee",
				FeeTxStatus:   database.FeeError,
			}
			if err := api.db.InsertNewTicket(ticket); err != nil {
				t.Fatal(err)
			}

			getTicket := func() database.Ticket {
				got, found, err := api.db.GetTicketByHash(ticket.Hash)
				if err != nil || !found {
					t.Fatalf("could not get ticket: found=%t, err=%v", found, err)
				}
				return got
			}
			setStatus := func(status database.FeeStatus) func() {
				return func() {
					if status == "" {
						return
					}
					changed := getTicket()
					changed.FeeTxStatus = status
					if err := api.db.UpdateTicket(changed); err != nil {
						t.Fatal(err)
					}
				}
			}

			b, err := json.Marshal(&types.PayFeeRequest{
				Timestamp:  time.Now().Unix(),
				TicketHash: ticket.Hash,
				FeeTx:      feeHex,
				VotingKey:  wif.String(),
				// Required by the request format.
				VoteChoices: map[string]string{},
			})
			if err != nil {
				t.Fatal(err)
			}

			w := httptest.NewRecorder()
			c, r := gin.CreateTestContext(w)
			r.POST("/", func(c *gin.Context) {
				c.Set(ticketKey, ticket)
				c.Set(knownTicketKey, true)
				c.Set(mondKey, &rpc.MondRPC{Caller: &payFeeMond{
					ticketHex: ticketHex,
					sendErr:   test.sendErr,
					onLookup:  setStatus(test.duringLookup),
					onSend:    setStatus(test.duringSend),
				}})
				c.Set(mondErrorKey, nil)
				c.Set(requestBytesKey, b)
				api.payFee(c)
			})
			c.Request, err = http.NewRequest(http.MethodPost, "/", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.ServeHTTP(w, c.Request)

			if test.wantErrCode == 0 {
				if w.Code != http.StatusOK {
					t.Fatalf("expected success, got %d: %s", w.Code, w.Body)
				}
			} else {
				var apiErr types.ErrorResponse
				if err := json.Unmarshal(w.Body.Bytes(), &apiErr); err != nil {
					t.Fatal(err)
				}
				if apiErr.Code != test.wantErrCode {
					t.Fatalf("expected error code %d, got %d: %s", test.wantErrCode, apiErr.Code, w.Body)
				}
			}

			got := getTicket()
			if got.FeeTxStatus != test.wantStatus {
				t.Fatalf("expected status %q, got %q", test.wantStatus, got.FeeTxStatus)
			}
			wantHash := feeHash
			if test.wantOldFee {
				wantHash = ticket.FeeTxHash
			}
			if got.FeeTxHash != wantHash {
				t.Fatalf("expected fee tx %q, got %q", wantHash, got.FeeTxHash)
			}
		})
	}
}
