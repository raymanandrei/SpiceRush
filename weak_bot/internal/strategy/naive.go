// Package strategy contains the bot's decision logic.
// The NaiveStrategy is intentionally simple — it's meant to be readable,
// not competitive. A smarter bot would extend or replace this.
package strategy

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/hackathon/smartbot/internal/client"
	"github.com/hackathon/smartbot/internal/game"
)

// Config holds the numeric knobs that control the bot's behavior.
// These are set from CLI flags in main.go.
type Config struct {
	BidMultiplier float64 // fraction of balance to bid in auctions
	PriceMargin   float64 // markup over supplier cost (e.g. 1.2 = 20% above cost)
	ContractQty   int     // units per tick per supplier contract
	ContractDur   int     // duration in ticks per supplier contract
	MaxContracts  int     // max simultaneous active+queued contracts
}

// NaiveStrategy plays the game with simple fixed rules.
type NaiveStrategy struct {
	cfg    Config
	client *client.Client
	state  *game.State

	// lastBidRounds tracks round IDs we already placed a bid on this auction
	// phase to avoid spamming bids every tick for the same round.
	lastBidRounds map[int64]bool

	// pendingBids counts successful PlaceBid calls that have not yet been
	// confirmed via SSE (i.e. WonStores hasn't caught up yet). Used together
	// with WonStores to stop bidding as soon as we've placed one winning bid,
	// without waiting for the SSE round-trip.
	pendingBids int

	// pricedSlots tracks which (storeId, category, tier) combinations have
	// already been priced so we don't spam the server with repeat calls.
	// map key format: "storeId:productCategory:qualityTier"
	// This is intentionally never reset — prices don't change during a game.
	pricedSlots map[string]bool
}

// New creates a NaiveStrategy.
func New(cfg Config, c *client.Client, s *game.State) *NaiveStrategy {
	return &NaiveStrategy{
		cfg:           cfg,
		client:        c,
		state:         s,
		lastBidRounds: make(map[int64]bool),
		pricedSlots:   make(map[string]bool),
	}
}
// OnTick is called once per game tick. It reads the current game state,
// decides what to do, and fires the appropriate REST calls.
func (n *NaiveStrategy) OnTick(ctx context.Context) {
	// Take a consistent snapshot — this copies the state so we don't need
	// to hold any lock while we do our decision logic.
	snap := n.state.Snapshot()

	slog.Debug("tick", "tick", snap.Tick, "phase", snap.Phase, "balance", snap.Balance,
		"stores", len(snap.MyStores), "wonStores", snap.WonStores, "contracts", len(snap.Contracts))

	switch snap.Phase {
	case "AUCTION":
		n.handleAuction(ctx, snap)
	case "PLAYING":
		n.handleContracts(ctx, snap)
		n.handlePricing(ctx, snap)
	case "FINISHED":
		n.logFinalPosition(snap)
	}
}

// handleAuction decides whether to bid and how much, iterating all open rounds.
func (n *NaiveStrategy) handleAuction(ctx context.Context, snap game.Snapshot) {
	if len(snap.ActiveAuctions) == 0 {
		return // no auction rounds open right now
	}

	for _, auction := range snap.ActiveAuctions {
		n.handleSingleAuction(ctx, snap, auction)
	}
}

// handleSingleAuction runs the bid logic for one open auction round.
func (n *NaiveStrategy) handleSingleAuction(ctx context.Context, snap game.Snapshot, auction *client.AuctionEvent) {
	// Sit out if we're already leading this round — no point outbidding ourselves.
	if auction.CurrentLeader == snap.TeamName {
		slog.Debug("auction: sitting out, already leading", "store", auction.StoreName)
		return
	}

	// Sit out on unrestricted rounds once we have (or expect to have) a store.
	// pendingBids covers the window between a successful PlaceBid call and the SSE
	// confirmation that increments WonStores — prevents winning multiple stores in
	// fast successive rounds before SSE catches up.
	if snap.WonStores+n.pendingBids > 0 && !auction.Restricted {
		slog.Debug("auction: sitting out, already own a store", "wonStores", snap.WonStores, "pendingBids", n.pendingBids)
		return
	}

	// Don't bid again on a round we already bid on (but lost the lead on).
	if n.lastBidRounds[auction.RoundId] {
		slog.Debug("auction: already bid this round", "roundId", auction.RoundId)
		return
	}

	// Bid a fixed fraction of our balance, but always above the current high bid.
	amount := int64(float64(snap.Balance) * n.cfg.BidMultiplier)
	if amount <= auction.CurrentHighBid {
		amount = auction.CurrentHighBid + 1
	}
	if amount < 1 {
		amount = 1
	}

	slog.Info("auction: placing bid", "store", auction.StoreName, "amount", amount, "currentHigh", auction.CurrentHighBid)
	if err := n.client.PlaceBid(ctx, auction.RoundId, amount); err != nil {
		slog.Warn("auction: bid failed", "err", err)
		return
	}
	n.lastBidRounds[auction.RoundId] = true
	n.pendingBids++ // optimistic: treat this as a won store until SSE confirms
}

// handleContracts signs supplier contracts up to the configured maximum.
func (n *NaiveStrategy) handleContracts(ctx context.Context, snap game.Snapshot) {
	if len(snap.MyStores) == 0 {
		return // can't contract without a store to deliver to
	}
	storeId := snap.MyStores[0].StoreId // deliver to our first store

	// Build a supplier lookup so we can resolve category+tier from supplierId.
	supplierById := make(map[int64]client.Supplier, len(snap.Suppliers))
	for _, s := range snap.Suppliers {
		supplierById[s.Id] = s
	}

	// Count contracts that are still alive (ACTIVE or QUEUED).
	activeCount := 0
	coveredCategories := make(map[string]bool)
	for _, c := range snap.Contracts {
		if c.Status == "ACTIVE" || c.Status == "QUEUED" {
			activeCount++
			if sup, ok := supplierById[c.SupplierId]; ok {
				coveredCategories[sup.ProductCategory+":"+sup.QualityTier] = true
			}
		}
	}

	if activeCount >= n.cfg.MaxContracts {
		return // already at the limit
	}

	// Try to add contracts up to the limit, one per uncovered supplier.
	for _, sup := range snap.Suppliers {
		if activeCount >= n.cfg.MaxContracts {
			break
		}
		key := sup.ProductCategory + ":" + sup.QualityTier
		if coveredCategories[key] {
			continue // already have a contract covering this category+tier
		}

		req := client.ContractRequest{
			SupplierId:      sup.Id,
			StoreId:         storeId,
			QuantityPerTick: n.cfg.ContractQty,
			OfferedPrice:    sup.PricePerUnit, // offer exactly cost; server sorts by offered price DESC
			DurationTicks:   n.cfg.ContractDur,
		}
		slog.Info("contracts: submitting", "supplier", sup.Name, "category", sup.ProductCategory, "tier", sup.QualityTier)
		if err := n.client.SubmitContract(ctx, req); err != nil {
			slog.Warn("contracts: submit failed", "supplier", sup.Name, "err", err)
			continue
		}
		coveredCategories[key] = true
		activeCount++
	}
}

// handlePricing sets shelf prices for products we have active contracts for.
func (n *NaiveStrategy) handlePricing(ctx context.Context, snap game.Snapshot) {
	if len(snap.MyStores) == 0 {
		return
	}

	// Build a lookup from supplierId → Supplier so we know the cost price.
	supplierById := make(map[int64]client.Supplier, len(snap.Suppliers))
	for _, s := range snap.Suppliers {
		supplierById[s.Id] = s
	}

	for _, store := range snap.MyStores {
		for _, contract := range snap.Contracts {
			if contract.Status != "ACTIVE" && contract.Status != "QUEUED" {
				continue
			}
			if contract.StoreId != store.StoreId {
				continue
			}

			sup, ok := supplierById[contract.SupplierId]
			if !ok {
				continue
			}

			// Have we already set a price for this slot?
			slotKey := fmt.Sprintf("%d:%s:%s", store.StoreId, sup.ProductCategory, sup.QualityTier)
			if n.pricedSlots[slotKey] {
				continue
			}

			price := int64(float64(sup.PricePerUnit) * n.cfg.PriceMargin)
			if price <= 0 {
				slog.Warn("pricing: computed price is zero or negative, skipping (check --price-margin)", "slotKey", slotKey)
				continue
			}
			req := client.PricingRequest{
				ProductCategory: sup.ProductCategory,
				QualityTier:     sup.QualityTier,
				Price:           price,
			}
			slog.Info("pricing: setting price", "store", store.StoreName,
				"category", sup.ProductCategory, "tier", sup.QualityTier, "price", price)
			if err := n.client.SetPricing(ctx, store.StoreId, req); err != nil {
				slog.Warn("pricing: set failed", "err", err)
				continue
			}
			n.pricedSlots[slotKey] = true
		}
	}
}

// logFinalPosition prints the bot's final leaderboard position.
func (n *NaiveStrategy) logFinalPosition(snap game.Snapshot) {
	for i, e := range snap.Leaderboard {
		if e.TeamName == snap.TeamName {
			slog.Info("game finished", "position", i+1, "team", e.TeamName,
				"score", e.Score, "balance", e.Balance, "totalRevenue", e.TotalRevenue)
			return
		}
	}
	slog.Info("game finished — could not find team in leaderboard",
		"teamName", snap.TeamName, "leaderboard_size", len(snap.Leaderboard))
}
