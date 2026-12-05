package strategy

import (
	"errors"
	"testing"

	"github.com/hackathon/smartbot/internal/client"
	"github.com/hackathon/smartbot/internal/game"
)

func TestReservationAndWholesaleStats(t *testing.T) {
	s := NewSmart(SmartConfig{DemandElasticityK: 3.0}, nil, nil)
	suppliers := []client.Supplier{
		{Id: 1, PricePerUnit: 18},
		{Id: 2, PricePerUnit: 20},
		{Id: 3, PricePerUnit: 22},
	}
	minW, avgW := s.wholesaleStats(suppliers)
	if minW != 18 {
		t.Fatalf("expected minW=18, got %d", minW)
	}
	if avgW != 20.0 {
		t.Fatalf("expected avgW=20.0, got %v", avgW)
	}
	if res := s.reservationPrice(suppliers); res != 60 {
		t.Fatalf("expected reservationPrice=60, got %d", res)
	}
}

func TestComputeOptimalPriceZeroStockProtectsRating(t *testing.T) {
	s := NewSmart(SmartConfig{PlayingTicks: 50, DemandElasticityK: 3.0}, nil, nil)
	snap := game.Snapshot{
		TeamName: "Alpha",
		Tick:     1,
		Zones: []client.ZoneStat{
			{
				ZoneId:     1,
				Population: 200,
				Stores: []client.StoreStat{
					{StoreId: 1, Rating: 3.0, OwnerTeam: "Alpha"},
					{StoreId: 2, Rating: 3.0, OwnerTeam: "Beta"},
				},
			},
		},
	}
	store := client.StoreState{StoreId: 1, Rating: 3.0, ShelfCapacity: 100}

	// Zero available stock on next tick -> price at reservationPrice (60) so willingDemand=0 and no stockout penalty.
	p := s.computeOptimalPrice(snap, store, 0, 0, 150, 18, 60)
	if p != 60 {
		t.Fatalf("expected defensive price=60 when stock=0, got %d", p)
	}
}

func TestComputeOptimalPriceAntiStockoutShield(t *testing.T) {
	s := NewSmart(SmartConfig{PlayingTicks: 50, DemandElasticityK: 3.0}, nil, nil)
	snap := game.Snapshot{
		TeamName: "Alpha",
		Tick:     5,
		Zones: []client.ZoneStat{
			{
				ZoneId:     1,
				Population: 200,
				Stores: []client.StoreStat{
					{StoreId: 1, Rating: 3.0, OwnerTeam: "Alpha"},
					{StoreId: 2, Rating: 3.0, OwnerTeam: "Beta"},
				},
			},
		},
	}
	store := client.StoreState{StoreId: 1, Rating: 3.0, ShelfCapacity: 150}

	// maxDemand=150, resPrice=60, available=30 -> willingDemand <= 30 requires price >= ceil(60*(1 - 30/150)) = 48.
	p := s.computeOptimalPrice(snap, store, 30, 30, 150, 18, 60)
	if p < 48 || p >= 60 {
		t.Fatalf("expected anti-stockout price in [48, 59], got %d", p)
	}
}

func TestComputeOptimalPriceEndGameLiquidation(t *testing.T) {
	s := NewSmart(SmartConfig{PlayingTicks: 50, DemandElasticityK: 3.0}, nil, nil)
	snap := game.Snapshot{
		TeamName: "Alpha",
		Tick:     49, // final tick next (50 - 49 == 1)
		Zones: []client.ZoneStat{
			{
				ZoneId:     1,
				Population: 200,
				Stores: []client.StoreStat{
					{StoreId: 1, Rating: 3.0, OwnerTeam: "Alpha"},
				},
			},
		},
	}
	store := client.StoreState{StoreId: 1, Rating: 3.0, ShelfCapacity: 300}

	// Excess stock (200) vs maxDemand (300) -> liquidate below base price (30), down to ~20, above minW (18).
	p := s.computeOptimalPrice(snap, store, 200, 200, 300, 18, 60)
	if p <= 18 || p >= 30 {
		t.Fatalf("expected end-game liquidation price in (18, 30), got %d", p)
	}
}

func TestParseDurationLimitError(t *testing.T) {
	err := errors.New("POST /contracts: HTTP 400 (Contract duration must not exceed the limit of 12 ticks)")
	limit, ok := parseDurationLimitError(err)
	if !ok || limit != 12 {
		t.Fatalf("expected (12, true), got (%d, %v)", limit, ok)
	}
}
