// Package game holds the bot's current understanding of the game world.
// It is shared between two goroutines (SSE reader and strategy), so all
// access is protected by a sync.RWMutex.
//
// sync.RWMutex allows multiple concurrent readers (RLock) or one exclusive
// writer (Lock). The SSE goroutine writes; the strategy goroutine reads.
package game

import (
	"sync"

	"github.com/hackathon/smartbot/internal/client"
)

// State holds everything the bot knows about the current game.
type State struct {
	// mu protects all fields below. Unexported fields are package-private in Go.
	mu sync.RWMutex

	Phase           string
	Tick            int64
	Balance         int64                        // from leaderboard in TickEvent, matched by team name
	MyStores        []client.StoreState          // from MarketEvent — only this team's stores
	Contracts       []client.ContractState       // from ContractsEvent — only this team's contracts
	Leaderboard     []client.LeaderboardEntry
	ActiveAuctions  map[int64]*client.AuctionEvent // keyed by roundId
	Suppliers       []client.Supplier              // supplier list (refreshed during PLAYING)
	TeamName        string                         // set once at startup from the api key lookup
	WonStores       int                            // rounds where we are/were the leader (auction wins)
	AuctionSettings *client.AuctionSettings
	Zones           []client.ZoneStat
	WorldStores     map[int64]client.StoreDetail
	StoreZones      map[int64][]int64
}

// New creates a State pre-populated with the static supplier list and team name.
func New(teamName string, balance int64, suppliers []client.Supplier) *State {
	return &State{
		TeamName:       teamName,
		Balance:        balance,
		Suppliers:      suppliers,
		ActiveAuctions: make(map[int64]*client.AuctionEvent),
		WorldStores:    make(map[int64]client.StoreDetail),
		StoreZones:     make(map[int64][]int64),
	}
}

// InitWorld populates static/initial map metadata from GET /game/state and GET /stores/{id}.
func (s *State) InitWorld(gs *client.GameStateInfo, details map[int64]client.StoreDetail) {
	if gs == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if gs.Phase != "" && s.Phase == "" {
		s.Phase = gs.Phase
	}
	if gs.AuctionSettings != nil {
		settingsCopy := *gs.AuctionSettings
		s.AuctionSettings = &settingsCopy
	}
	for id, d := range details {
		s.WorldStores[id] = d
	}

	storeMap := make(map[int64]client.GameStoreInfo, len(gs.Stores))
	for _, st := range gs.Stores {
		storeMap[st.Id] = st
		if _, exists := s.WorldStores[st.Id]; !exists {
			s.WorldStores[st.Id] = client.StoreDetail{
				Id:     st.Id,
				Name:   st.Name,
				Rating: st.Rating,
				Owner:  st.Owner,
			}
		}
	}

	if len(gs.Zones) > 0 {
		storeZones := make(map[int64][]int64)
		// Only initialize Zones if we don't already have fresher ZoneStats.
		buildZones := len(s.Zones) == 0
		var zones []client.ZoneStat
		for _, z := range gs.Zones {
			var zoneStores []client.StoreStat
			for _, sid := range z.StoreIds {
				storeZones[sid] = append(storeZones[sid], z.Id)
				if buildZones {
					st := storeMap[sid]
					zoneStores = append(zoneStores, client.StoreStat{
						StoreId:   sid,
						StoreName: st.Name,
						Rating:    st.Rating,
						OwnerTeam: st.Owner,
					})
				}
			}
			if buildZones {
				zones = append(zones, client.ZoneStat{
					ZoneId:     z.Id,
					ZoneName:   z.Name,
					Population: z.Population,
					Stores:     zoneStores,
				})
			}
		}
		s.StoreZones = storeZones
		if buildZones {
			s.Zones = zones
		}
	}
}

// UpdateSuppliers refreshes the live supplier capacity/price list.
func (s *State) UpdateSuppliers(suppliers []client.Supplier) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Suppliers = suppliers
}

// UpdateBalance updates the cached cash balance (e.g. from GET /teams/me).
func (s *State) UpdateBalance(balance int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Balance = balance
}

// Apply updates the state based on a received SSE event.
// This is called by the SSE goroutine under a write lock.
func (s *State) Apply(ev client.Event) {
	// Lock() acquires an exclusive write lock. Unlock() releases it.
	// 'defer' ensures Unlock() runs even if the function panics.
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case ev.Tick != nil:
		s.Phase = ev.Tick.Phase
		s.Tick = ev.Tick.Tick
		s.Leaderboard = ev.Tick.Leaderboard
		// Update our balance from the leaderboard entry matching our team name
		for _, e := range ev.Tick.Leaderboard {
			if e.TeamName == s.TeamName {
				s.Balance = e.Balance
				break
			}
		}
	case ev.Market != nil:
		s.MyStores = ev.Market.Stores
		for _, ms := range ev.Market.Stores {
			if d, ok := s.WorldStores[ms.StoreId]; ok {
				d.Rating = ms.Rating
				d.ShelfCapacity = ms.ShelfCapacity
				d.Owner = s.TeamName
				d.Inventory = ms.Inventory
				s.WorldStores[ms.StoreId] = d
			} else {
				s.WorldStores[ms.StoreId] = client.StoreDetail{
					Id:            ms.StoreId,
					Name:          ms.StoreName,
					Rating:        ms.Rating,
					ShelfCapacity: ms.ShelfCapacity,
					Owner:         s.TeamName,
					Inventory:     ms.Inventory,
				}
			}
		}
	case ev.Contracts != nil:
		s.Contracts = ev.Contracts.Contracts
	case ev.Auction != nil:
		a := ev.Auction
		if a.Status == "CLOSED" {
			delete(s.ActiveAuctions, a.RoundId)
		} else {
			// Track stores we've won: if we become leader on a new round, increment.
			if a.CurrentLeader == s.TeamName {
				if _, alreadySeen := s.ActiveAuctions[a.RoundId]; !alreadySeen {
					s.WonStores++
				} else if s.ActiveAuctions[a.RoundId].CurrentLeader != s.TeamName {
					s.WonStores++
				}
			}
			s.ActiveAuctions[a.RoundId] = a
		}
		s.Phase = "AUCTION"
	case ev.ZoneStats != nil:
		s.Zones = ev.ZoneStats.Zones
		storeZones := make(map[int64][]int64)
		for _, z := range ev.ZoneStats.Zones {
			for _, st := range z.Stores {
				storeZones[st.StoreId] = append(storeZones[st.StoreId], z.ZoneId)
				if d, ok := s.WorldStores[st.StoreId]; ok {
					d.Rating = st.Rating
					d.Owner = st.OwnerTeam
					s.WorldStores[st.StoreId] = d
				}
			}
		}
		if len(storeZones) > 0 {
			s.StoreZones = storeZones
		}
	}
}

// Snapshot returns a consistent copy of the state for the strategy to read.
// Copying avoids holding the read lock during slow strategy logic.
func (s *State) Snapshot() Snapshot {
	// RLock() acquires a shared read lock — multiple goroutines can hold it simultaneously.
	s.mu.RLock()
	defer s.mu.RUnlock()

	auctions := make(map[int64]*client.AuctionEvent, len(s.ActiveAuctions))
	for k, v := range s.ActiveAuctions {
		cp := *v
		auctions[k] = &cp
	}

	worldStores := make(map[int64]client.StoreDetail, len(s.WorldStores))
	for k, v := range s.WorldStores {
		worldStores[k] = v
	}

	storeZones := make(map[int64][]int64, len(s.StoreZones))
	for k, v := range s.StoreZones {
		storeZones[k] = append([]int64{}, v...)
	}

	var auctionSettings *client.AuctionSettings
	if s.AuctionSettings != nil {
		cp := *s.AuctionSettings
		auctionSettings = &cp
	}

	return Snapshot{
		Phase:           s.Phase,
		Tick:            s.Tick,
		Balance:         s.Balance,
		TeamName:        s.TeamName,
		WonStores:       s.WonStores,
		MyStores:        append([]client.StoreState{}, s.MyStores...),
		Contracts:       append([]client.ContractState{}, s.Contracts...),
		Leaderboard:     append([]client.LeaderboardEntry{}, s.Leaderboard...),
		ActiveAuctions:  auctions,
		Suppliers:       append([]client.Supplier{}, s.Suppliers...),
		AuctionSettings: auctionSettings,
		Zones:           append([]client.ZoneStat{}, s.Zones...),
		WorldStores:     worldStores,
		StoreZones:      storeZones,
	}
}

// Snapshot is an immutable point-in-time copy of the game state.
// The strategy works from a Snapshot so it never needs to hold a lock.
type Snapshot struct {
	Phase           string
	Tick            int64
	Balance         int64
	TeamName        string
	WonStores       int
	MyStores        []client.StoreState
	Contracts       []client.ContractState
	Leaderboard     []client.LeaderboardEntry
	ActiveAuctions  map[int64]*client.AuctionEvent
	Suppliers       []client.Supplier
	AuctionSettings *client.AuctionSettings
	Zones           []client.ZoneStat
	WorldStores     map[int64]client.StoreDetail
	StoreZones      map[int64][]int64
}
