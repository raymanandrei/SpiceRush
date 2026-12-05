// Package client contains all types that mirror the game server's JSON API.
// The `json:"fieldName"` tags tell Go's JSON library what field names to use
// when encoding/decoding — they must match the server's Java record fields exactly.
package client

// --- SSE event types (received from GET /stream) ---

// TickEvent is broadcast every game tick. It carries the current phase,
// tick number, and the public leaderboard.
type TickEvent struct {
	Tick        int64              `json:"tick"`
	Phase       string             `json:"phase"`
	Leaderboard []LeaderboardEntry `json:"leaderboard"`
}

// LeaderboardEntry is one team's public standing.
type LeaderboardEntry struct {
	TeamName     string `json:"teamName"`
	Score        int64  `json:"score"`
	Balance      int64  `json:"balance"`
	TotalRevenue int64  `json:"totalRevenue"`
}

// AuctionEvent is broadcast when an auction round is open or closes.
type AuctionEvent struct {
	RoundId        int64    `json:"roundId"`
	StoreName      string   `json:"storeName"`
	ShelfCapacity  int      `json:"shelfCapacity"`
	CurrentHighBid int64    `json:"currentHighBid"`
	CurrentLeader  string   `json:"currentLeader"`
	EndsAtEpochMs  int64    `json:"endsAtEpochMs"`
	Restricted     bool     `json:"restricted"`
	Status         string   `json:"status"` // "OPEN" or "CLOSED"
	ZoneNames      []string `json:"zoneNames"`
	WinOutcome     string   `json:"winOutcome"`
}

// MarketEvent carries inventory/rating info for the calling team's stores.
type MarketEvent struct {
	Stores []StoreState `json:"stores"`
}

// StoreState is the state of one store in a MarketEvent.
type StoreState struct {
	StoreId        int64           `json:"storeId"`
	StoreName      string          `json:"storeName"`
	Rating         float64         `json:"rating"`
	ShelfCapacity  int             `json:"shelfCapacity"`
	UsedShelfSpace int             `json:"usedShelfSpace"`
	Inventory      []InventoryItem `json:"inventory"`
}

// InventoryItem is one product/quality slot in a store's inventory.
type InventoryItem struct {
	ProductCategory string `json:"productCategory"`
	QualityTier     string `json:"qualityTier"`
	Quantity        int    `json:"quantity"`
}

// ContractsEvent carries the calling team's active and queued contracts.
type ContractsEvent struct {
	Contracts []ContractState `json:"contracts"`
}

// ContractState is one supplier contract's current state.
type ContractState struct {
	ContractId      int64  `json:"contractId"`
	SupplierId      int64  `json:"supplierId"`
	SupplierName    string `json:"supplierName"`
	StoreId         int64  `json:"storeId"`
	QuantityPerTick int    `json:"quantityPerTick"`
	OfferedPrice    int64  `json:"offeredPrice"`
	DurationTicks   int    `json:"durationTicks"`
	StartTick       *int64 `json:"startTick"` // pointer because it can be null (QUEUED contracts)
	EndTick         int64  `json:"endTick"`
	Status          string `json:"status"` // "QUEUED", "ACTIVE", "CANCELLED", "EXPIRED"
}

// ZoneStatsEvent carries public zone and store data every tick.
type ZoneStatsEvent struct {
	Zones []ZoneStat `json:"zones"`
}

// ZoneStat is one zone's demographics and its stores.
type ZoneStat struct {
	ZoneId     int64       `json:"zoneId"`
	ZoneName   string      `json:"zoneName"`
	Population int         `json:"population"`
	Stores     []StoreStat `json:"stores"`
}

// StoreStat is one store's public info within a zone.
type StoreStat struct {
	StoreId   int64   `json:"storeId"`
	StoreName string  `json:"storeName"`
	Rating    float64 `json:"rating"`
	OwnerTeam string  `json:"ownerTeam"` // empty string if unowned
}

// --- REST request/response types ---

// Supplier is returned by GET /suppliers.
type Supplier struct {
	Id              int64  `json:"id"`
	Name            string `json:"name"`
	ProductCategory string `json:"productCategory"`
	QualityTier     string `json:"qualityTier"`
	PricePerUnit    int64  `json:"pricePerUnit"`
	CapacityPerTick int    `json:"capacityPerTick"`
	UsedCapacity    int    `json:"usedCapacity"`
}

// TeamInfo is returned by GET /teams/me.
type TeamInfo struct {
	TeamName string `json:"teamName"`
	Balance  int64  `json:"balance"`
}

// AuctionSettings holds public auction configuration from GET /game/state.
type AuctionSettings struct {
	StartingBalance      int64 `json:"startingBalance"`
	RoundDurationSeconds int   `json:"roundDurationSeconds"`
	PollIntervalMs       int64 `json:"pollIntervalMs"`
	BidCooldownMs        int64 `json:"bidCooldownMs"`
	MaxStoresPerTeam     int   `json:"maxStoresPerTeam"`
	MinBid               int64 `json:"minBid"`
	MaxBid               int64 `json:"maxBid"`
}

// GameStoreInfo is one store entry in GET /game/state.
type GameStoreInfo struct {
	Id     int64   `json:"id"`
	Name   string  `json:"name"`
	Rating float64 `json:"rating"`
	Owner  string  `json:"owner"`
}

// GameZoneInfo is one zone entry in GET /game/state.
type GameZoneInfo struct {
	Id         int64   `json:"id"`
	Name       string  `json:"name"`
	Population int     `json:"population"`
	StoreIds   []int64 `json:"storeIds"`
}

// StoreDetail is returned by GET /stores/{id}.
type StoreDetail struct {
	Id            int64           `json:"id"`
	Name          string          `json:"name"`
	Rating        float64         `json:"rating"`
	ShelfCapacity int             `json:"shelfCapacity"`
	Owner         string          `json:"owner"`
	Inventory     []InventoryItem `json:"inventory"`
}

// GameStateInfo is returned by GET /game/state.
type GameStateInfo struct {
	Phase           string           `json:"phase"`
	Tick            int64            `json:"tick"`
	AuctionSettings *AuctionSettings `json:"auctionSettings"`
	Stores          []GameStoreInfo  `json:"stores"`
	Zones           []GameZoneInfo   `json:"zones"`
}

// BidRequest is the body for POST /auction/bid.
type BidRequest struct {
	RoundId int64 `json:"roundId"`
	Amount  int64 `json:"amount"`
}

// ContractRequest is the body for POST /contracts.
type ContractRequest struct {
	SupplierId      int64 `json:"supplierId"`
	StoreId         int64 `json:"storeId"`
	QuantityPerTick int   `json:"quantityPerTick"`
	OfferedPrice    int64 `json:"offeredPrice"`
	DurationTicks   int   `json:"durationTicks"`
}

// PricingRequest is the body for PUT /stores/{id}/pricing.
type PricingRequest struct {
	ProductCategory string `json:"productCategory"`
	QualityTier     string `json:"qualityTier"`
	Price           int64  `json:"price"`
}
