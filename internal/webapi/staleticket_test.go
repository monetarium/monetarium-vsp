// Copyright (c) 2026 The Monetarium developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package webapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-vsp/database"
	"github.com/monetarium/monetarium-vsp/rpc"
	"github.com/monetarium/monetarium-vsp/types"
)

// feeAddressMond is a mond which knows every transaction and has a best block.
type feeAddressMond struct{}

func (feeAddressMond) String() string { return "test" }

func (feeAddressMond) Call(_ context.Context, method string, res any, _ ...any) error {
	switch method {
	case "getrawtransaction":
	case "getbestblockhash":
		*res.(*string) = "hash"
	case "getblockheader":
		b, err := (&wire.BlockHeader{Height: 1000, SBits: 1e8}).Bytes()
		if err != nil {
			return err
		}
		*res.(*string) = hex.EncodeToString(b)
	default:
		return fmt.Errorf("unexpected method %s", method)
	}
	return nil
}

// TestStaleTicket ensures that handlers which read a ticket before a new fee tx
// is stored do not replace the new fee tx when they store their own changes.
func TestStaleTicket(t *testing.T) {
	const agenda, choice = "agenda", "yes"

	tests := map[string]struct {
		handler func(*gin.Context)
		request func(ticketHash string) any
		// changed returns true if the handler stored its own changes.
		changed func(database.Ticket) bool
	}{
		"feeAddress": {
			handler: api.feeAddress,
			request: func(ticketHash string) any {
				return types.FeeAddressRequest{
					Timestamp:  time.Now().Unix(),
					TicketHash: ticketHash,
					TicketHex:  "00",
					ParentHex:  "00",
				}
			},
			changed: func(ticket database.Ticket) bool { return !ticket.FeeExpired() },
		},
		"setVoteChoices": {
			handler: api.setVoteChoices,
			request: func(ticketHash string) any {
				return types.SetVoteChoicesRequest{
					Timestamp:    time.Now().Unix(),
					TicketHash:   ticketHash,
					VoteChoices:  map[string]string{},
					TSpendPolicy: map[string]string{ticketHash: choice},
				}
			},
			changed: func(ticket database.Ticket) bool { return ticket.TSpendPolicy[ticket.Hash] == choice },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			stale := database.Ticket{
				Hash:         randString(64, hexCharset),
				FeeAddress:   randString(35, hexCharset),
				Confirmed:    true,
				VoteChoices:  map[string]string{agenda: choice},
				TSpendPolicy: map[string]string{},
				FeeTxHash:    "old fee",
				FeeTxStatus:  database.FeeError,
			}
			stored := stale
			stored.FeeTxHash = "new fee"
			stored.FeeTxStatus = database.FeeBroadcast
			if err := api.db.InsertNewTicket(stored); err != nil {
				t.Fatal(err)
			}

			b, err := json.Marshal(test.request(stale.Hash))
			if err != nil {
				t.Fatal(err)
			}

			w := httptest.NewRecorder()
			c, r := gin.CreateTestContext(w)
			r.POST("/", func(c *gin.Context) {
				c.Set(ticketKey, stale)
				c.Set(knownTicketKey, true)
				c.Set(commitmentAddressKey, "")
				c.Set(mondKey, &rpc.MondRPC{Caller: feeAddressMond{}})
				c.Set(mondErrorKey, nil)
				c.Set(walletsKey, []*rpc.WalletRPC{{}})
				c.Set(requestBytesKey, b)
				test.handler(c)
			})
			c.Request, err = http.NewRequest(http.MethodPost, "/", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.ServeHTTP(w, c.Request)
			if w.Code != http.StatusOK {
				t.Fatalf("expected success, got %d: %s", w.Code, w.Body)
			}

			got, _, err := api.db.GetTicketByHash(stale.Hash)
			if err != nil {
				t.Fatal(err)
			}
			if got.FeeTxHash != stored.FeeTxHash || got.FeeTxStatus != stored.FeeTxStatus {
				t.Fatalf("new fee tx was overwritten: hash=%q, status=%q", got.FeeTxHash, got.FeeTxStatus)
			}
			if !test.changed(got) {
				t.Fatalf("changes were not stored: %+v", got)
			}
		})
	}
}
