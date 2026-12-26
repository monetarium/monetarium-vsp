// Copyright (c) 2020-2023 The Decred developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package vspm

import (
	"context"
	"errors"
	"strings"
	"time"

	mondtypes "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-vsp/database"
	"github.com/monetarium/monetarium-vsp/rpc"
)

// update uses the latest available information from mond to update all of the
// data in the vspm database. When appropriate it will also broadcast pending
// fee transactions and add tickets to voting wallets.
func (v *Vspm) update(ctx context.Context) {
	const funcName = "update"

	mondClient, _, err := v.mond.Client()
	if err != nil {
		v.log.Errorf("%s: %v", funcName, err)
		return
	}

	v.updateTickets(ctx, mondClient)
}

func (v *Vspm) updateTickets(ctx context.Context, mondClient *rpc.MondRPC) {
	const funcName = "updateTickets"

	// Transactions and tickets which mond does not know are given up below, so
	// wait until it knows all of the mined ones.
	synced, err := mondClient.IsSynced()
	if err != nil {
		v.log.Errorf("%s: mond.IsSynced error: %v", funcName, err)
		return
	}
	if !synced {
		v.log.Warnf("%s: mond is not synced yet, skipping update", funcName)
		return
	}

	// Step 1/5: Update the database with any tickets which now have 6+
	// confirmations.
	v.updateUnconfirmed(ctx, mondClient)
	if ctx.Err() != nil {
		return
	}

	// Step 2/5: Broadcast fee tx for tickets which are confirmed.
	v.broadcastFees(ctx, mondClient)
	if ctx.Err() != nil {
		return
	}

	// Step 3/5: Resume processing of fees which were given up but which mond
	// knows after all.
	v.recoverFees(ctx, mondClient)
	if ctx.Err() != nil {
		return
	}

	// Step 4/5: Add tickets with confirmed fees to voting wallets.
	v.addToWallets(ctx, mondClient)
	if ctx.Err() != nil {
		return
	}

	// Step 5/5: Set ticket outcome in database if any tickets are
	// voted/revoked.
	v.setOutcomes(ctx, mondClient)
	if ctx.Err() != nil {
		return
	}
}

func (v *Vspm) updateUnconfirmed(ctx context.Context, mondClient *rpc.MondRPC) {
	const funcName = "updateUnconfirmed"

	unconfirmed, err := v.db.GetUnconfirmedTickets()
	if err != nil {
		v.log.Errorf("%s: db.GetUnconfirmedTickets error: %v", funcName, err)
		return
	}

	for _, ticket := range unconfirmed {
		// Exit early if context has been canceled.
		if ctx.Err() != nil {
			return
		}

		tktTx, err := mondClient.GetRawTransaction(ticket.Hash)
		if err != nil {
			// If mond does not know the ticket, it probably was never mined and
			// has been removed from the mempool. For example, a ticket purchase tx
			// close to an sdiff change, or a ticket purchase tx which expired. But
			// it can also mean that mond was restarted and lost its mempool, so
			// only remove the ticket from the db after some time. Until then the
			// fee tx and the alternate signing address are needed if it is mined.
			if rpc.IsNoTxInfo(err) {
				if time.Since(time.Unix(ticket.FeeExpiration, 0)) < unknownTicketRetention {
					continue
				}

				v.log.Infof("Removing unconfirmed ticket from db - no information available "+
					"about transaction (ticketHash=%s)", ticket.Hash)

				err = v.db.DeleteTicket(ticket)
				if err != nil {
					v.log.Errorf("%s: db.DeleteTicket error (ticketHash=%s): %v",
						funcName, ticket.Hash, err)
					continue
				}

				// This will not error if an alternate signing address does not
				// exist for ticket.
				err = v.db.DeleteAltSignAddr(ticket.Hash)
				if err != nil {
					v.log.Errorf("%s: db.DeleteAltSignAddr error (ticketHash=%s): %v",
						funcName, ticket.Hash, err)
				}
			} else {
				v.log.Errorf("%s: mond.GetRawTransaction for ticket failed (ticketHash=%s): %v",
					funcName, ticket.Hash, err)
			}

			continue
		}

		if tktTx.Confirmations >= requiredConfs {
			err = v.db.ModifyTicket(ticket.Hash, func(t *database.Ticket) error {
				t.PurchaseHeight = tktTx.BlockHeight
				t.Confirmed = true
				return nil
			})
			if err != nil {
				v.log.Errorf("%s: db.ModifyTicket error, failed to set ticket as confirmed (ticketHash=%s): %v",
					funcName, ticket.Hash, err)
				continue
			}

			v.log.Infof("Ticket confirmed (ticketHash=%s)", ticket.Hash)
		}
	}
}

func (v *Vspm) broadcastFees(ctx context.Context, mondClient *rpc.MondRPC) {
	const funcName = "broadcastFees"

	pending, err := v.db.GetPendingFees()
	if err != nil {
		v.log.Errorf("%s: db.GetPendingFees error: %v", funcName, err)
		return
	}

	for _, ticket := range pending {
		// Exit early if context has been canceled.
		if ctx.Err() != nil {
			return
		}

		err = mondClient.SendRawTransaction(ticket.FeeTxHex)
		switch {
		case err == nil:
			v.log.Infof("Fee tx broadcast for ticket (ticketHash=%s, feeHash=%s)",
				ticket.Hash, ticket.FeeTxHash)
			v.setFeeTxStatus(ticket, database.FeeBroadcast)
		case rpc.IsTxRejected(err):
			v.log.Errorf("%s: Fee tx rejected by mond (ticketHash=%s): %v",
				funcName, ticket.Hash, err)
			v.setFeeTxStatus(ticket, database.FeeError)
		default:
			v.log.Errorf("%s: mond.SendRawTransaction for fee tx failed, will retry (ticketHash=%s): %v",
				funcName, ticket.Hash, err)
		}
	}
}

// setFeeTxStatus changes the fee tx status of a ticket in the database, unless
// the ticket got another fee tx or fee tx status since it was read. Returns true
// if the status was changed.
func (v *Vspm) setFeeTxStatus(ticket database.Ticket, status database.FeeStatus) bool {
	updated, err := v.db.SetFeeTxStatus(ticket.Hash, ticket.FeeTxHash, ticket.FeeTxStatus, status)
	if err != nil {
		v.log.Errorf("db.SetFeeTxStatus error, failed to set fee tx status to %s (ticketHash=%s): %v",
			status, ticket.Hash, err)
	}
	return updated
}

// recoverFees finds fee transactions with error status which mond knows after
// all, either because they were given up too early or because they reached the
// network in another way, and sets them back to broadcast. Otherwise the ticket
// would not be added to voting wallets.
func (v *Vspm) recoverFees(ctx context.Context, mondClient *rpc.MondRPC) {
	const funcName = "recoverFees"

	errored, err := v.db.GetErroredFees()
	if err != nil {
		v.log.Errorf("%s: db.GetErroredFees error: %v", funcName, err)
		return
	}
	if len(errored) == 0 {
		return
	}

	bestBlock, err := mondClient.GetBlockCount()
	if err != nil {
		v.log.Errorf("%s: mond.GetBlockCount error: %v", funcName, err)
		return
	}

	for _, ticket := range errored {
		// Exit early if context has been canceled.
		if ctx.Err() != nil {
			return
		}

		// Skip tickets which can no longer vote.
		maturityHeight := ticket.PurchaseHeight + int64(v.network.TicketMaturity)
		if bestBlock > maturityHeight+int64(v.network.TicketExpiry) {
			continue
		}
		if bestBlock >= maturityHeight {
			live, err := mondClient.ExistsLiveTicket(ticket.Hash)
			if err != nil {
				v.log.Errorf("%s: mond.ExistsLiveTicket error (ticketHash=%s): %v",
					funcName, ticket.Hash, err)
				continue
			}
			if !live {
				continue
			}
		}

		_, err = mondClient.GetRawTransaction(ticket.FeeTxHash)
		if err != nil {
			if !rpc.IsNoTxInfo(err) {
				v.log.Errorf("%s: mond.GetRawTransaction for fee tx failed (feeTxHash=%s, ticketHash=%s): %v",
					funcName, ticket.FeeTxHash, ticket.Hash, err)
			}
			continue
		}

		if v.setFeeTxStatus(ticket, database.FeeBroadcast) {
			v.log.Infof("Recovered fee tx which had error status (ticketHash=%s, feeHash=%s)",
				ticket.Hash, ticket.FeeTxHash)
		}
	}
}

// confirmFee checks the broadcast fee tx of a ticket. If it has enough
// confirmations, the fee is set to confirmed, ticket is updated to match the
// database, and the ticket tx is returned. Otherwise nil is returned.
func (v *Vspm) confirmFee(mondClient *rpc.MondRPC, ticket *database.Ticket) *mondtypes.TxRawResult {
	const funcName = "confirmFee"

	feeTx, err := mondClient.GetRawTransaction(ticket.FeeTxHash)
	if rpc.IsNoTxInfo(err) {
		v.resendFee(mondClient, *ticket)
		return nil
	}
	if err != nil {
		v.log.Errorf("%s: mond.GetRawTransaction for fee tx failed, will retry (feeTxHash=%s, ticketHash=%s): %v",
			funcName, ticket.FeeTxHash, ticket.Hash, err)
		return nil
	}

	if feeTx.Confirmations < requiredConfs {
		return nil
	}

	// Get the ticket before the fee is set to confirmed, because a confirmed fee
	// is not looked at again.
	rawTicket, err := mondClient.GetRawTransaction(ticket.Hash)
	if err != nil {
		v.log.Errorf("%s: mond.GetRawTransaction for ticket failed, will retry (ticketHash=%s): %v",
			funcName, ticket.Hash, err)
		return nil
	}

	err = v.db.ModifyTicket(ticket.Hash, func(t *database.Ticket) error {
		// We no longer need the hex once the tx is confirmed on-chain.
		t.FeeTxHex = ""
		t.FeeTxStatus = database.FeeConfirmed
		*ticket = *t
		return nil
	})
	if err != nil {
		v.log.Errorf("%s: db.ModifyTicket error, failed to set fee tx as confirmed (ticketHash=%s): %v",
			funcName, ticket.Hash, err)
		return nil
	}
	v.log.Infof("Fee tx confirmed (ticketHash=%s)", ticket.Hash)

	return rawTicket
}

// resendFee broadcasts a fee tx which was broadcast before but is no longer
// known to mond, for example because mond was restarted and lost its mempool. The
// fee is given up only if mond does not accept it again.
func (v *Vspm) resendFee(mondClient *rpc.MondRPC, ticket database.Ticket) {
	const funcName = "resendFee"

	err := mondClient.SendRawTransaction(ticket.FeeTxHex)
	if err == nil {
		// Look it up again, because mond reports any rejected tx as a duplicate
		// if it was mined recently, even if its block has been disconnected.
		_, err = mondClient.GetRawTransaction(ticket.FeeTxHash)
		if err == nil {
			v.log.Infof("Fee tx was unknown to mond and has been broadcast again (ticketHash=%s, feeHash=%s)",
				ticket.Hash, ticket.FeeTxHash)
			return
		}
	}

	if rpc.IsTxRejected(err) || rpc.IsNoTxInfo(err) {
		v.log.Errorf("%s: Fee tx is unknown to mond and was not accepted again (ticketHash=%s, feeHash=%s): %v",
			funcName, ticket.Hash, ticket.FeeTxHash, err)
		v.setFeeTxStatus(ticket, database.FeeError)
		return
	}

	v.log.Errorf("%s: Fee tx is unknown to mond and broadcasting it again failed, will retry (ticketHash=%s, feeHash=%s): %v",
		funcName, ticket.Hash, ticket.FeeTxHash, err)
}

func (v *Vspm) addToWallets(ctx context.Context, mondClient *rpc.MondRPC) {
	const funcName = "addToWallets"

	unconfirmedFees, err := v.db.GetUnconfirmedFees()
	if err != nil {
		v.log.Errorf("%s: db.GetUnconfirmedFees error: %v", funcName, err)
		return
	}

	walletClients, failedConnections := v.wallets.Clients()
	if len(walletClients) == 0 {
		v.log.Errorf("%s: Could not connect to any wallets", funcName)
		return
	}
	if len(failedConnections) > 0 {
		v.log.Errorf("%s: Failed to connect to %d wallet(s), proceeding with only %d",
			funcName, len(failedConnections), len(walletClients))
	}

	for _, ticket := range unconfirmedFees {
		// Exit early if context has been canceled.
		if ctx.Err() != nil {
			return
		}

		// If fee is confirmed, add ticket to voting wallets.
		rawTicket := v.confirmFee(mondClient, &ticket)
		if rawTicket != nil {
			// Count how many wallets the ticket is added to for logging.
			added := 0
			for _, walletClient := range walletClients {
				err = walletClient.AddTicketForVoting(ticket.VotingWIF, rawTicket.BlockHash, rawTicket.Hex)
				if err != nil {
					v.log.Errorf("%s: monwallet.AddTicketForVoting error (wallet=%s, ticketHash=%s): %v",
						funcName, walletClient.String(), ticket.Hash, err)
					continue
				}
				added++

				// Set consensus vote choices on voting wallets.
				for agenda, choice := range ticket.VoteChoices {
					err = walletClient.SetVoteChoice(agenda, choice, ticket.Hash)
					if err != nil {
						if strings.Contains(err.Error(), "no agenda with ID") {
							v.log.Warnf("%s: Removing invalid agenda from ticket vote choices (ticketHash=%s, agenda=%s)",
								funcName, ticket.Hash, agenda)
							delete(ticket.VoteChoices, agenda)
							err = v.db.UpdateTicket(ticket)
							if err != nil {
								v.log.Errorf("%s: db.UpdateTicket error, failed to remove invalid agenda (ticketHash=%s): %v",
									funcName, ticket.Hash, err)
							}
						} else {
							v.log.Errorf("%s: monwallet.SetVoteChoice error (wallet=%s, ticketHash=%s): %v",
								funcName, walletClient.String(), ticket.Hash, err)
						}
					}
				}

				// Set tspend policy on voting wallets.
				for tspend, policy := range ticket.TSpendPolicy {
					err = walletClient.SetTSpendPolicy(tspend, policy, ticket.Hash)
					if err != nil {
						v.log.Errorf("%s: monwallet.SetTSpendPolicy failed (wallet=%s, ticketHash=%s): %v",
							funcName, walletClient.String(), ticket.Hash, err)
					}
				}

				// Set treasury policy on voting wallets.
				for key, policy := range ticket.TreasuryPolicy {
					err = walletClient.SetTreasuryPolicy(key, policy, ticket.Hash)
					if err != nil {
						v.log.Errorf("%s: monwallet.SetTreasuryPolicy failed (wallet=%s, ticketHash=%s): %v",
							funcName, walletClient.String(), ticket.Hash, err)
					}
				}
			}

			v.log.Infof("Ticket added to %s (ticketHash=%s)",
				pluralize(added, "voting wallet"),
				ticket.Hash)
		}
	}
}

func (v *Vspm) setOutcomes(ctx context.Context, mondClient *rpc.MondRPC) {
	const funcName = "setOutcomes"

	votableTickets, err := v.db.GetVotableTickets()
	if err != nil {
		v.log.Errorf("%s: db.GetVotableTickets failed: %v", funcName, err)
		return
	}

	// If the database has no votable tickets, there is nothing more to do.
	if len(votableTickets) == 0 {
		return
	}

	var startHeight int64
	if v.lastScannedBlock == 0 {
		// Use the earliest height at which a votable ticket matured if vspm has
		// not performed a scan for spent tickets since it started. This will
		// catch any tickets which were spent whilst vspm was offline.
		startHeight = votableTickets.EarliestPurchaseHeight() + int64(v.network.TicketMaturity)

		// That maturity height is in the future when every votable ticket was
		// bought within the last TicketMaturity blocks — the normal state of a
		// new VSP, or of any VSP right after its first ticket of the day. None
		// of those tickets can have been spent yet, so there is nothing to
		// scan; findSpentTickets would reject the range and log an error on
		// every block until the chain caught up.
		bestBlock, err := mondClient.GetBlockCount()
		if err != nil {
			v.log.Errorf("%s: mond.GetBlockCount error: %v", funcName, err)
			return
		}
		if startHeight > bestBlock {
			return
		}
	} else {
		startHeight = v.lastScannedBlock
	}

	spent, endHeight, err := v.findSpentTickets(ctx, mondClient, votableTickets, startHeight)
	if err != nil {
		// Don't log error if shutdown was requested, just return.
		if errors.Is(err, context.Canceled) {
			return
		}

		v.log.Errorf("%s: findSpentTickets error: %v", funcName, err)
		return
	}

	v.lastScannedBlock = endHeight

	for _, spentTicket := range spent {
		// Exit early if context has been canceled.
		if ctx.Err() != nil {
			return
		}

		dbTicket := spentTicket.dbTicket

		switch {
		case spentTicket.voted():
			dbTicket.Outcome = database.Voted
		case spentTicket.missed():
			dbTicket.Outcome = database.Missed
		default:
			dbTicket.Outcome = database.Expired
		}

		err = v.db.UpdateTicket(dbTicket)
		if err != nil {
			v.log.Errorf("%s: db.UpdateTicket error, failed to set ticket outcome (ticketHash=%s): %v",
				funcName, dbTicket.Hash, err)
			continue
		}

		v.log.Infof("Ticket %s at height %d (ticketHash=%s)",
			dbTicket.Outcome, spentTicket.heightSpent, dbTicket.Hash)
	}
}
