package strategy

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hackathon/smartbot/internal/client"
	"github.com/hackathon/smartbot/internal/game"
)

var durationLimitRe = regexp.MustCompile(`limit of (\d+) ticks`)

// SmartConfig configures the competitive Spice Rush bot strategy.
type SmartConfig struct {
	PlayingTicks      int64   // configured playingTicks (0 = unknown/auto)
	DemandElasticityK float64 // default 3.0
	DemandPerCustomer float64 // default 1.5
	MaxContractFrac   float64 // default 0.1
}

// SmartStrategy implements profit-maximizing auction bidding, pipelined
// supplier contracting, and rating-aware anti-stockout dynamic pricing.
type SmartStrategy struct {
	cfg    SmartConfig
	client *client.Client
	state  *game.State

	lastProcessedTick int64
	lastBidAt         time.Time
	nextAllowedBidAt  time.Time
	failedBidRounds   map[int64]bool
	lastSetPrice      map[int64]int64
	queuedSinceTick   map[int64]int64
	knownMaxDur        int
	playingTicksKnown  bool
	worldSynced        bool
	postAuctionSynced  bool
	prevActiveAuctions int
}

// NewSmart creates a SmartStrategy with sensible defaults.
func NewSmart(cfg SmartConfig, c *client.Client, s *game.State) *SmartStrategy {
	if cfg.DemandElasticityK <= 0 {
		cfg.DemandElasticityK = 3.0
	}
	if cfg.DemandPerCustomer <= 0 {
		cfg.DemandPerCustomer = 1.5
	}
	if cfg.MaxContractFrac <= 0 || cfg.MaxContractFrac > 1.0 {
		cfg.MaxContractFrac = 0.1
	}

	knownMaxDur := 5
	playingTicksKnown := cfg.PlayingTicks > 0
	if playingTicksKnown {
		fracCap := int(math.Floor(float64(cfg.PlayingTicks) * cfg.MaxContractFrac))
		if fracCap < 1 {
			fracCap = 1
		}
		if int64(fracCap) > cfg.PlayingTicks {
			fracCap = int(cfg.PlayingTicks)
		}
		knownMaxDur = fracCap
	}

	return &SmartStrategy{
		cfg:               cfg,
		client:            c,
		state:             s,
		lastProcessedTick: -1,
		failedBidRounds:   make(map[int64]bool),
		lastSetPrice:      make(map[int64]int64),
		queuedSinceTick:   make(map[int64]int64),
		knownMaxDur:       knownMaxDur,
		playingTicksKnown: playingTicksKnown,
	}
}

// OnTick reacts to the latest game snapshot based on the current phase.
func (s *SmartStrategy) OnTick(ctx context.Context) {
	snap := s.state.Snapshot()

	switch snap.Phase {
	case "LOBBY":
		if !s.worldSynced || len(snap.Zones) == 0 {
			s.syncWorld(ctx)
		}
	case "AUCTION":
		if !s.worldSynced || len(snap.Zones) == 0 || len(snap.WorldStores) == 0 || len(snap.ActiveAuctions) < s.prevActiveAuctions {
			s.syncWorld(ctx)
			snap = s.state.Snapshot()
		}
		s.prevActiveAuctions = len(snap.ActiveAuctions)
		s.handleAuction(ctx, snap)
	case "PLAYING":
		if !s.postAuctionSynced || len(snap.WorldStores) == 0 {
			s.syncWorld(ctx)
			s.postAuctionSynced = true
			snap = s.state.Snapshot()
		}
		if snap.Tick != s.lastProcessedTick {
			s.lastProcessedTick = snap.Tick
			s.handlePlaying(ctx, snap)
		}
	case "FINISHED":
		s.logFinalPosition(snap)
	}
}

func (s *SmartStrategy) syncWorld(ctx context.Context) {
	gs, err := s.client.GetGameState(ctx)
	if err != nil {
		slog.Debug("smart: syncWorld GetGameState failed", "err", err)
		return
	}
	details := make(map[int64]client.StoreDetail, len(gs.Stores))
	for _, st := range gs.Stores {
		d, err := s.client.GetStore(ctx, st.Id)
		if err != nil {
			details[st.Id] = client.StoreDetail{
				Id:     st.Id,
				Name:   st.Name,
				Rating: st.Rating,
				Owner:  st.Owner,
			}
			continue
		}
		details[st.Id] = *d
	}
	s.state.InitWorld(gs, details)
	if len(gs.Stores) > 0 {
		s.worldSynced = true
	}
	if me, err := s.client.GetMe(ctx); err == nil {
		s.state.UpdateBalance(me.Balance)
	}
}

// --- Economy & Valuation Helpers ---

func (s *SmartStrategy) wholesaleStats(suppliers []client.Supplier) (minPrice int64, avgPrice float64) {
	if len(suppliers) == 0 {
		return 20, 20.0
	}
	minPrice = math.MaxInt64
	var sum int64
	for _, sup := range suppliers {
		if sup.PricePerUnit < minPrice {
			minPrice = sup.PricePerUnit
		}
		sum += sup.PricePerUnit
	}
	return minPrice, float64(sum) / float64(len(suppliers))
}

func (s *SmartStrategy) reservationPrice(suppliers []client.Supplier) int64 {
	minW, avgW := s.wholesaleStats(suppliers)
	res := int64(math.Round(s.cfg.DemandElasticityK * avgW))
	if res < minW*2 {
		res = minW * 2
	}
	if res < 10 {
		res = 10
	}
	return res
}

func (s *SmartStrategy) storeZonesForNameOrID(snap game.Snapshot, storeID int64, storeName string, eventZoneNames []string) []client.ZoneStat {
	var matched []client.ZoneStat
	for _, z := range snap.Zones {
		for _, st := range z.Stores {
			if (storeID != 0 && st.StoreId == storeID) || (storeName != "" && st.StoreName == storeName) {
				matched = append(matched, z)
				break
			}
		}
	}
	if len(matched) > 0 || len(eventZoneNames) == 0 {
		return matched
	}
	zoneNameSet := make(map[string]bool, len(eventZoneNames))
	for _, zn := range eventZoneNames {
		zoneNameSet[zn] = true
	}
	for _, z := range snap.Zones {
		if zoneNameSet[z.ZoneName] {
			matched = append(matched, z)
		}
	}
	return matched
}

func (s *SmartStrategy) estimateStoreLifetimeProfit(snap game.Snapshot, storeID int64, storeName string, shelfCap int, eventZoneNames []string) float64 {
	zones := s.storeZonesForNameOrID(snap, storeID, storeName, eventZoneNames)
	if len(zones) == 0 {
		// Fallback estimate if zone metadata is temporarily unavailable.
		return float64(shelfCap) * 8.0 * float64(maxInt64(s.cfg.PlayingTicks, 50))
	}

	var estCustomers float64
	for _, z := range zones {
		n := len(z.Stores)
		if n < 1 {
			n = 1
		}
		estCustomers += float64(z.Population) / float64(n)
	}
	estMaxDemand := estCustomers * s.cfg.DemandPerCustomer
	effUnitsPerTick := math.Min(estMaxDemand*0.52, float64(shelfCap))
	if effUnitsPerTick < 1 {
		effUnitsPerTick = 1
	}

	minW, _ := s.wholesaleStats(snap.Suppliers)
	resPrice := float64(s.reservationPrice(snap.Suppliers))
	estMarginPerUnit := math.Max(1.0, resPrice*0.45-float64(minW))

	ticks := s.cfg.PlayingTicks
	if ticks <= 0 {
		ticks = 50
	}
	return effUnitsPerTick * estMarginPerUnit * float64(ticks)
}

// --- Auction Phase ---

func (s *SmartStrategy) handleAuction(ctx context.Context, snap game.Snapshot) {
	// Ensure any store already won has a defensive initial price before PLAYING begins.
	// Setting price = reservationPrice ensures 0 stockout penalty on tick 1 when shelves are empty.
	resPrice := s.reservationPrice(snap.Suppliers)
	s.ensureInitialStorePrices(ctx, snap, resPrice)

	if len(snap.ActiveAuctions) == 0 {
		return
	}

	now := time.Now()
	if now.Before(s.nextAllowedBidAt) {
		return
	}

	cooldownMs := int64(500)
	maxStoresPerTeam := 2
	minBid := int64(1)
	maxBidCap := int64(1_000_000)
	roundDurationMs := int64(10_000)
	startingBalance := snap.Balance

	if snap.AuctionSettings != nil {
		if snap.AuctionSettings.BidCooldownMs > 0 {
			cooldownMs = snap.AuctionSettings.BidCooldownMs
		}
		if snap.AuctionSettings.MaxStoresPerTeam > 0 {
			maxStoresPerTeam = snap.AuctionSettings.MaxStoresPerTeam
		}
		if snap.AuctionSettings.MinBid > 0 {
			minBid = snap.AuctionSettings.MinBid
		}
		if snap.AuctionSettings.MaxBid > 0 {
			maxBidCap = snap.AuctionSettings.MaxBid
		}
		if snap.AuctionSettings.RoundDurationSeconds > 0 {
			roundDurationMs = int64(snap.AuctionSettings.RoundDurationSeconds) * 1000
		}
		if snap.AuctionSettings.StartingBalance > 0 {
			startingBalance = snap.AuctionSettings.StartingBalance
		}
	}

	if now.Sub(s.lastBidAt) < time.Duration(cooldownMs+40)*time.Millisecond {
		return
	}

	ownedCount, leadingCount := s.countOwnedAndLeading(snap)

	// Sort open auctions by deadline ascending so urgent rounds are handled first.
	open := make([]*client.AuctionEvent, 0, len(snap.ActiveAuctions))
	for _, a := range snap.ActiveAuctions {
		if a.Status == "OPEN" {
			open = append(open, a)
		}
	}
	sort.Slice(open, func(i, j int) bool {
		if open[i].EndsAtEpochMs == open[j].EndsAtEpochMs {
			return open[i].RoundId < open[j].RoundId
		}
		return open[i].EndsAtEpochMs < open[j].EndsAtEpochMs
	})

	// In parallel auctions, allow a wider bidding window so cooldown doesn't starve rounds.
	snipeWindowMs := minInt64(1200, maxInt64(600, roundDurationMs/3))
	if len(open) > 1 {
		parallelWindow := int64(len(open))*(cooldownMs+150) + 800
		if parallelWindow > snipeWindowMs {
			snipeWindowMs = minInt64(parallelWindow, maxInt64(snipeWindowMs, roundDurationMs-500))
		}
	}

	for _, auction := range open {
		if auction.CurrentLeader == snap.TeamName || s.failedBidRounds[auction.RoundId] {
			continue
		}
		if ownedCount+leadingCount >= maxStoresPerTeam && !auction.Restricted {
			continue
		}

		timeLeftMs := auction.EndsAtEpochMs - now.UnixMilli()
		if timeLeftMs <= 100 {
			continue // too close to deadline; avoid wasting cooldown
		}
		if timeLeftMs > snipeWindowMs {
			continue // wait to snipe near round end without triggering bidding wars
		}

		maxBid := s.computeMaxBid(snap, auction, ownedCount, maxStoresPerTeam, startingBalance, maxBidCap)
		amount := auction.CurrentHighBid + 1
		if amount < minBid {
			amount = minBid
		}
		if amount > maxBid {
			slog.Debug("auction: skipping, exceeds maxBid", "store", auction.StoreName, "needed", amount, "maxBid", maxBid)
			continue
		}

		slog.Info("auction: placing snipe bid",
			"store", auction.StoreName,
			"roundId", auction.RoundId,
			"amount", amount,
			"maxBid", maxBid,
			"timeLeftMs", timeLeftMs)

		s.lastBidAt = time.Now()
		err := s.client.PlaceBid(ctx, auction.RoundId, amount)
		if err != nil {
			var apiErr *client.APIError
			if errors.As(err, &apiErr) {
				if apiErr.StatusCode == 429 && apiErr.RetryAfterMs > 0 {
					s.nextAllowedBidAt = time.Now().Add(time.Duration(apiErr.RetryAfterMs+40) * time.Millisecond)
				} else if apiErr.Code == "STORE_CAP_REACHED" || apiErr.StatusCode == 409 {
					s.failedBidRounds[auction.RoundId] = true
				}
			}
			slog.Warn("auction: bid rejected", "store", auction.StoreName, "err", err)
			return
		}
		// Respect cooldown before bidding on any subsequent parallel round.
		return
	}
}

func (s *SmartStrategy) countOwnedAndLeading(snap game.Snapshot) (owned int, leading int) {
	ownedSet := make(map[string]bool)
	for _, ms := range snap.MyStores {
		ownedSet[ms.StoreName] = true
	}
	for _, ws := range snap.WorldStores {
		if ws.Owner == snap.TeamName {
			ownedSet[ws.Name] = true
		}
	}
	for _, z := range snap.Zones {
		for _, st := range z.Stores {
			if st.OwnerTeam == snap.TeamName {
				ownedSet[st.StoreName] = true
			}
		}
	}
	for _, a := range snap.ActiveAuctions {
		if a.Status == "OPEN" && a.CurrentLeader == snap.TeamName {
			if !ownedSet[a.StoreName] {
				leading++
			}
		}
	}
	return len(ownedSet), leading
}

func (s *SmartStrategy) computeMaxBid(snap game.Snapshot, auction *client.AuctionEvent, ownedCount, maxStoresPerTeam int, startingBalance, maxBidCap int64) int64 {
	minW, _ := s.wholesaleStats(snap.Suppliers)

	// Always retain enough working capital to buy stock for our stores.
	slotsLeft := maxInt(1, maxStoresPerTeam-ownedCount)
	perStoreStockReserve := maxInt64(int64(auction.ShelfCapacity)*minW*2, minW*40)
	minWorkingCapital := maxInt64(int64(float64(startingBalance)*0.15), perStoreStockReserve*int64(slotsLeft))
	affordable := snap.Balance - minWorkingCapital
	if affordable <= 0 {
		return 0
	}

	// Find storeId if known in WorldStores.
	var storeID int64
	for _, ws := range snap.WorldStores {
		if ws.Name == auction.StoreName {
			storeID = ws.Id
			break
		}
	}

	lifetimeProfit := s.estimateStoreLifetimeProfit(snap, storeID, auction.StoreName, auction.ShelfCapacity, auction.ZoneNames)
	economicMax := int64(lifetimeProfit * 0.55)

	// Rank unowned stores so we don't burn slots early on weak single-zone stores.
	var unownedProfits []float64
	for _, ws := range snap.WorldStores {
		if ws.Owner != "" {
			continue
		}
		cap := ws.ShelfCapacity
		if cap <= 0 {
			cap = auction.ShelfCapacity
		}
		unownedProfits = append(unownedProfits, s.estimateStoreLifetimeProfit(snap, ws.Id, ws.Name, cap, nil))
	}
	if len(unownedProfits) > maxStoresPerTeam*2 {
		sort.Float64s(unownedProfits)
		median := unownedProfits[len(unownedProfits)/2]
		if lifetimeProfit < median {
			economicMax = int64(float64(economicMax) * 0.35)
		}
	}

	res := minInt64(affordable, economicMax)
	res = minInt64(res, maxBidCap)
	if res < 0 {
		return 0
	}
	return res
}

func (s *SmartStrategy) ensureInitialStorePrices(ctx context.Context, snap game.Snapshot, resPrice int64) {
	for _, ws := range snap.WorldStores {
		if ws.Owner != snap.TeamName {
			continue
		}
		if _, set := s.lastSetPrice[ws.Id]; set {
			continue
		}
		req := client.PricingRequest{
			ProductCategory: "PRODUCE",
			QualityTier:     "STANDARD",
			Price:           resPrice,
		}
		if err := s.client.SetPricing(ctx, ws.Id, req); err != nil {
			slog.Debug("auction: initial defensive pricing failed", "storeId", ws.Id, "err", err)
			continue
		}
		s.lastSetPrice[ws.Id] = resPrice
		slog.Info("auction: set defensive initial price", "store", ws.Name, "price", resPrice)
	}
}

// --- PLAYING Phase ---

func (s *SmartStrategy) handlePlaying(ctx context.Context, snap game.Snapshot) {
	// If game continues past our initial PlayingTicks guess, disable the end-game cutoff
	// so we never prematurely stop trading on longer custom games.
	if s.playingTicksKnown && snap.Tick >= s.cfg.PlayingTicks {
		s.playingTicksKnown = false
		slog.Info("smart: game exceeded configured playingTicks, disabling end-game cutoff", "tick", snap.Tick)
	}

	// Refresh live supplier capacity every tick.
	if suppliers, err := s.client.GetSuppliers(ctx); err == nil {
		s.state.UpdateSuppliers(suppliers)
		snap.Suppliers = suppliers
	}

	if len(snap.MyStores) == 0 {
		return
	}

	s.cleanupStuckContracts(ctx, snap)
	s.manageContracts(ctx, snap)
	s.managePricing(ctx, snap)
}

func (s *SmartStrategy) cleanupStuckContracts(ctx context.Context, snap game.Snapshot) {
	supByID := make(map[int64]client.Supplier, len(snap.Suppliers))
	for _, sup := range snap.Suppliers {
		supByID[sup.Id] = sup
	}

	for _, c := range snap.Contracts {
		if c.Status != "QUEUED" {
			delete(s.queuedSinceTick, c.ContractId)
			continue
		}
		if _, seen := s.queuedSinceTick[c.ContractId]; !seen {
			s.queuedSinceTick[c.ContractId] = snap.Tick
		}

		// A queued contract with EndTick <= Tick+1 can never deliver (activates at Tick+1, first delivery at Tick+2).
		cannotDeliver := c.EndTick <= snap.Tick+1
		waitedTicks := snap.Tick - s.queuedSinceTick[c.ContractId]
		freeCap := 0
		if sup, ok := supByID[c.SupplierId]; ok {
			freeCap = sup.CapacityPerTick - sup.UsedCapacity
		}
		stuckInQueue := waitedTicks >= 2 && freeCap < c.QuantityPerTick

		if cannotDeliver || stuckInQueue {
			slog.Info("contracts: cancelling unactivatable/stuck queued contract",
				"contractId", c.ContractId, "endTick", c.EndTick, "tick", snap.Tick, "waited", waitedTicks)
			if err := s.client.CancelContract(ctx, c.ContractId); err != nil {
				slog.Warn("contracts: cancel failed", "contractId", c.ContractId, "err", err)
			} else {
				delete(s.queuedSinceTick, c.ContractId)
			}
		}
	}
}

func (s *SmartStrategy) manageContracts(ctx context.Context, snap game.Snapshot) {
	if len(snap.Suppliers) == 0 {
		return
	}

	remainingTicks := int64(0)
	if s.playingTicksKnown {
		remainingTicks = s.cfg.PlayingTicks - snap.Tick
		// A contract submitted now activates at Tick+1 and first delivers at Tick+2.
		if remainingTicks < 2 {
			return
		}
	}

	resPrice := s.reservationPrice(snap.Suppliers)
	availableCash := snap.Balance

	// Sort suppliers by PricePerUnit ascending; tie-break by free capacity descending.
	suppliers := append([]client.Supplier{}, snap.Suppliers...)
	sort.Slice(suppliers, func(i, j int) bool {
		if suppliers[i].PricePerUnit == suppliers[j].PricePerUnit {
			fi := suppliers[i].CapacityPerTick - suppliers[i].UsedCapacity
			fj := suppliers[j].CapacityPerTick - suppliers[j].UsedCapacity
			return fi > fj
		}
		return suppliers[i].PricePerUnit < suppliers[j].PricePerUnit
	})

	// Track remaining free capacity locally as we submit contracts this tick.
	freeCap := make(map[int64]int, len(suppliers))
	for _, sup := range suppliers {
		rem := sup.CapacityPerTick - sup.UsedCapacity
		if rem < 0 {
			rem = 0
		}
		freeCap[sup.Id] = rem
	}

	for _, store := range snap.MyStores {
		currentStock := storeStock(store)
		maxDemand := s.estimateStoreMaxDemand(snap, store)
		if maxDemand < 1 {
			maxDemand = float64(store.ShelfCapacity)
		}

		// Analyze live contracts for this store.
		deliveringNext := 0
		coveredAfterNext := false
		hasQueued := false
		for _, c := range snap.Contracts {
			if c.StoreId != store.StoreId {
				continue
			}
			if c.Status == "QUEUED" && c.EndTick >= snap.Tick+2 {
				hasQueued = true
				coveredAfterNext = true
			}
			if c.Status == "ACTIVE" {
				if c.EndTick >= snap.Tick+1 {
					deliveringNext += c.QuantityPerTick
				}
				if c.EndTick >= snap.Tick+2 {
					coveredAfterNext = true
				}
			}
		}

		if coveredAfterNext || hasQueued {
			continue
		}

		// Target units per tick (~55% of maxDemand matches competitive price ~0.45*resPrice).
		desiredPerTick := int(math.Round(maxDemand * 0.55))
		if desiredPerTick < 1 {
			desiredPerTick = 1
		}
		if desiredPerTick > store.ShelfCapacity {
			desiredPerTick = store.ShelfCapacity
		}

		// Avoid overflowing the shelf: cap order if current inventory is already high.
		expectedOnShelf := currentStock + deliveringNext - int(math.Round(maxDemand*0.45))
		if expectedOnShelf < 0 {
			expectedOnShelf = 0
		}
		maxSafeOrder := store.ShelfCapacity - expectedOnShelf
		if maxSafeOrder <= 0 {
			continue // shelf is already full enough
		}
		if desiredPerTick > maxSafeOrder {
			desiredPerTick = maxSafeOrder
		}

		// End-game stock check: don't over-order if remaining shelf stock covers remaining ticks.
		if s.playingTicksKnown {
			totalNeededRemaining := int(math.Ceil(maxDemand*0.50*float64(remainingTicks))) - (currentStock + deliveringNext)
			if totalNeededRemaining <= 0 {
				continue
			}
			deliverableTicks := minInt(s.knownMaxDur-1, int(remainingTicks)-1)
			if deliverableTicks >= 1 && desiredPerTick*deliverableTicks > totalNeededRemaining+desiredPerTick/2 {
				adjusted := int(math.Ceil(float64(totalNeededRemaining) / float64(deliverableTicks)))
				if adjusted < 1 {
					adjusted = 1
				}
				if adjusted < desiredPerTick {
					desiredPerTick = adjusted
				}
			}
		}

		dur := s.knownMaxDur
		if dur < 2 {
			dur = 2 // durationTicks=1 always expires before delivering
		}
		if s.playingTicksKnown && int64(dur) > remainingTicks {
			dur = int(remainingTicks)
		}
		if dur < 2 {
			continue
		}

		req, ok := s.pickSupplierAndBuildContract(suppliers, freeCap, store.StoreId, desiredPerTick, dur, resPrice, availableCash)
		if !ok {
			continue
		}

		err := s.client.SubmitContract(ctx, req)
		if err != nil {
			// Auto-discover max duration limit from server validation message and retry once.
			if limit, matched := parseDurationLimitError(err); matched && limit >= 2 && limit < req.DurationTicks {
				s.knownMaxDur = limit
				req.DurationTicks = limit
				slog.Info("contracts: discovered max duration limit", "limit", limit)
				err = s.client.SubmitContract(ctx, req)
			}
		}
		if err != nil {
			slog.Warn("contracts: submit failed", "store", store.StoreName, "err", err)
			continue
		}

		cost := req.OfferedPrice * int64(req.QuantityPerTick) * int64(req.DurationTicks)
		availableCash -= cost
		freeCap[req.SupplierId] = maxInt(0, freeCap[req.SupplierId]-req.QuantityPerTick)
		slog.Info("contracts: signed",
			"store", store.StoreName,
			"supplierId", req.SupplierId,
			"qty", req.QuantityPerTick,
			"offeredPrice", req.OfferedPrice,
			"dur", req.DurationTicks,
			"cost", cost)
	}
}

func (s *SmartStrategy) pickSupplierAndBuildContract(
	suppliers []client.Supplier,
	freeCap map[int64]int,
	storeID int64,
	desiredQty int,
	dur int,
	resPrice int64,
	availableCash int64,
) (client.ContractRequest, bool) {
	maxProfitableOffer := resPrice/2 - 1
	if maxProfitableOffer < 1 {
		maxProfitableOffer = 1
	}

	var chosen *client.Supplier
	qty := desiredQty
	var offered int64

	// 1. Prefer cheapest supplier with full free capacity.
	for i := range suppliers {
		sup := &suppliers[i]
		if sup.PricePerUnit > maxProfitableOffer {
			continue
		}
		if freeCap[sup.Id] >= desiredQty {
			chosen = sup
			offered = sup.PricePerUnit
			// If capacity is tight (less than 2x our order), bid +1 to beat base offers in queue.
			if freeCap[sup.Id] < desiredQty*2 && sup.PricePerUnit+1 < maxProfitableOffer {
				offered = sup.PricePerUnit + 1
			}
			break
		}
	}

	// 2. Otherwise take cheapest supplier with at least partial free capacity.
	if chosen == nil {
		for i := range suppliers {
			sup := &suppliers[i]
			if sup.PricePerUnit > maxProfitableOffer || freeCap[sup.Id] <= 0 {
				continue
			}
			chosen = sup
			qty = minInt(desiredQty, freeCap[sup.Id])
			offered = sup.PricePerUnit + 1
			if offered > maxProfitableOffer {
				offered = sup.PricePerUnit
			}
			break
		}
	}

	// 3. If all suppliers are at 100% capacity, compete in queue on the cheapest supplier.
	if chosen == nil {
		sup := &suppliers[0]
		if sup.PricePerUnit <= maxProfitableOffer && sup.CapacityPerTick > 0 {
			chosen = sup
			qty = minInt(desiredQty, sup.CapacityPerTick)
			offered = minInt64(maxProfitableOffer, sup.PricePerUnit+2)
		}
	}

	if chosen == nil || qty <= 0 {
		return client.ContractRequest{}, false
	}

	// Fit within available cash by adjusting qty first, then dur (preserving dur >= 2).
	totalCost := offered * int64(qty) * int64(dur)
	if totalCost > availableCash {
		maxQty := int(availableCash / (offered * int64(dur)))
		if maxQty >= 1 {
			qty = maxQty
		} else {
			dur = int(availableCash / offered)
			if dur > s.knownMaxDur {
				dur = s.knownMaxDur
			}
			if dur < 2 {
				return client.ContractRequest{}, false
			}
			qty = 1
		}
	}

	return client.ContractRequest{
		SupplierId:      chosen.Id,
		StoreId:         storeID,
		QuantityPerTick: qty,
		OfferedPrice:    offered,
		DurationTicks:   dur,
	}, true
}

func (s *SmartStrategy) managePricing(ctx context.Context, snap game.Snapshot) {
	minW, _ := s.wholesaleStats(snap.Suppliers)
	resPrice := s.reservationPrice(snap.Suppliers)

	for _, store := range snap.MyStores {
		currentStock := storeStock(store)
		deliveringNext := 0
		for _, c := range snap.Contracts {
			if c.StoreId == store.StoreId && c.Status == "ACTIVE" && c.EndTick >= snap.Tick+1 {
				deliveringNext += c.QuantityPerTick
			}
		}
		availableNextTick := currentStock + deliveringNext
		maxDemand := s.estimateStoreMaxDemand(snap, store)

		targetPrice := s.computeOptimalPrice(snap, store, currentStock, availableNextTick, maxDemand, minW, resPrice)

		if prev, ok := s.lastSetPrice[store.StoreId]; ok && prev == targetPrice {
			continue
		}

		req := client.PricingRequest{
			ProductCategory: "PRODUCE",
			QualityTier:     "STANDARD",
			Price:           targetPrice,
		}
		if err := s.client.SetPricing(ctx, store.StoreId, req); err != nil {
			slog.Warn("pricing: update failed", "store", store.StoreName, "price", targetPrice, "err", err)
			continue
		}
		s.lastSetPrice[store.StoreId] = targetPrice
		slog.Info("pricing: updated",
			"store", store.StoreName,
			"price", targetPrice,
			"stock", currentStock,
			"deliveringNext", deliveringNext,
			"maxDemand", int(math.Round(maxDemand)),
			"rating", store.Rating)
	}
}

func (s *SmartStrategy) computeOptimalPrice(
	snap game.Snapshot,
	store client.StoreState,
	currentStock int,
	availableNextTick int,
	maxDemand float64,
	minW int64,
	resPrice int64,
) int64 {
	// If zero stock will be available on the next tick, price at reservationPrice so
	// willingDemand == 0 and the store incurs ZERO stockout penalty.
	if availableNextTick <= 0 {
		return resPrice
	}

	hasRival, bestRivalRating := s.rivalStatsForStore(snap, store.StoreId)

	// Base price selection:
	// - Monopoly zones: pure revenue optimum at 0.50 * reservationPrice.
	// - Competitive zones: price slightly below 0.50 * reservationPrice to win zone price delta
	//   and compound rating; shift up toward 0.47 * reservationPrice once rating lead is established.
	baseFrac := 0.50
	if hasRival {
		if store.Rating < 3.6 || store.Rating <= bestRivalRating+0.25 {
			baseFrac = 0.42
		} else {
			baseFrac = 0.47
		}
	}
	basePrice := int64(math.Round(float64(resPrice) * baseFrac))
	floorPrice := minW + 2
	if floorPrice >= resPrice {
		floorPrice = minW + 1
	}
	if basePrice < floorPrice {
		basePrice = floorPrice
	}
	if basePrice >= resPrice {
		basePrice = resPrice - 1
	}

	if maxDemand <= 0 {
		return basePrice
	}

	isLastTick := s.playingTicksKnown && (s.cfg.PlayingTicks-snap.Tick) == 1
	willingAtBase := int(math.Round(maxDemand * math.Max(0, 1.0-float64(basePrice)/float64(resPrice))))

	if isLastTick {
		// End-game liquidation: sell all remaining stock above minWholesale.
		if willingAtBase < currentStock {
			liqPrice := int64(math.Floor(float64(resPrice) * (1.0 - float64(currentStock)/maxDemand)))
			if liqPrice < minW+1 {
				liqPrice = minW + 1
			}
			if liqPrice < basePrice {
				return liqPrice
			}
		}
		return basePrice
	}

	// Anti-stockout shield: if willing demand exceeds available stock, raise price so
	// willingDemand <= availableNextTick. Turns stockout penalty (-0.05) into +0.004 reward + higher margin!
	if willingAtBase > availableNextTick {
		protectPrice := int64(math.Ceil(float64(resPrice) * (1.0 - float64(availableNextTick)/maxDemand)))
		if protectPrice < basePrice {
			protectPrice = basePrice
		}
		if protectPrice >= resPrice {
			protectPrice = resPrice - 1
		}
		return protectPrice
	}

	return basePrice
}

func (s *SmartStrategy) estimateStoreMaxDemand(snap game.Snapshot, store client.StoreState) float64 {
	var totalCustomers float64
	for _, z := range snap.Zones {
		var sumRatings float64
		inZone := false
		for _, st := range z.Stores {
			if st.OwnerTeam != "" {
				sumRatings += st.Rating
			}
			if st.StoreId == store.StoreId {
				inZone = true
			}
		}
		if !inZone || sumRatings <= 0 {
			continue
		}
		customers := math.Round(float64(z.Population) * store.Rating / sumRatings)
		totalCustomers += math.Round(customers * s.cfg.DemandPerCustomer)
	}
	return totalCustomers
}

func (s *SmartStrategy) rivalStatsForStore(snap game.Snapshot, storeID int64) (hasRival bool, bestRating float64) {
	for _, z := range snap.Zones {
		inZone := false
		for _, st := range z.Stores {
			if st.StoreId == storeID {
				inZone = true
				break
			}
		}
		if !inZone {
			continue
		}
		for _, st := range z.Stores {
			if st.OwnerTeam != "" && st.OwnerTeam != snap.TeamName {
				hasRival = true
				if st.Rating > bestRating {
					bestRating = st.Rating
				}
			}
		}
	}
	return hasRival, bestRating
}

func (s *SmartStrategy) logFinalPosition(snap game.Snapshot) {
	for i, e := range snap.Leaderboard {
		if e.TeamName == snap.TeamName {
			slog.Info("game finished", "position", i+1, "team", e.TeamName,
				"score", e.Score, "balance", e.Balance, "totalRevenue", e.TotalRevenue)
			return
		}
	}
	slog.Info("game finished", "teamName", snap.TeamName, "leaderboardSize", len(snap.Leaderboard))
}

func storeStock(store client.StoreState) int {
	if store.UsedShelfSpace > 0 {
		return store.UsedShelfSpace
	}
	total := 0
	for _, item := range store.Inventory {
		total += item.Quantity
	}
	return total
}

func parseDurationLimitError(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	matches := durationLimitRe.FindStringSubmatch(err.Error())
	if len(matches) < 2 {
		return 0, false
	}
	n, convErr := strconv.Atoi(strings.TrimSpace(matches[1]))
	if convErr != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
