// Command bot is the playbot entry point.
// Run with --help to see all available flags.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/hackathon/smartbot/internal/client"
	"github.com/hackathon/smartbot/internal/game"
	"github.com/hackathon/smartbot/internal/strategy"
)

func main() {
	// --- Parse CLI flags ---
	// flag.String/Float64/Int register a flag and return a pointer to its value.
	// The value is filled in after flag.Parse() is called below.
	serverURL    := flag.String("server",             "http://localhost:8080", "Game server base URL")
	apiKey       := flag.String("api-key",            "",                      "Team API key (required)")
	strategyName := flag.String("strategy",           "smart",                 "Bot strategy: smart or naive")
	playingTicks := flag.Int64("playing-ticks",       50,                      "Expected game length in ticks (for smart strategy)")
	elasticityK  := flag.Float64("elasticity-k",      3.0,                     "Demand elasticity factor k (for smart strategy)")
	demandPerCust := flag.Float64("demand-per-customer", 1.5,                  "Demand per customer per tick (for smart strategy)")
	maxContractFrac := flag.Float64("max-contract-frac", 0.1,                  "Max contract duration fraction of playingTicks")
	bidMult      := flag.Float64("bid-multiplier",    0.3,                     "Fraction of balance to bid (naive strategy)")
	priceMargin  := flag.Float64("price-margin",      1.2,                     "Price markup over supplier cost (naive strategy)")
	contractQty  := flag.Int("contract-qty",          10,                      "Units per tick per supplier contract (naive strategy)")
	contractDur  := flag.Int("contract-dur",          20,                      "Duration in ticks per supplier contract (naive strategy)")
	maxContracts := flag.Int("max-contracts",         3,                       "Max simultaneous active contracts (naive strategy)")
	logLevel     := flag.String("log-level",          "info",                  "Log level: debug, info, or error")

	flag.Parse()

	if *apiKey == "" {
		slog.Error("--api-key is required")
		os.Exit(1)
	}

	// Configure structured logging (slog is Go's built-in structured logger).
	level := slog.LevelInfo
	switch *logLevel {
	case "debug":
		level = slog.LevelDebug
	case "error":
		level = slog.LevelError
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	slog.Info("starting playbot", "server", *serverURL)

	// --- Bootstrap ---
	// context.Background() is the root context. We'll cancel it on shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := client.New(*serverURL, *apiKey)

	// Fetch the supplier list once at startup. It never changes.
	suppliers, err := c.GetSuppliers(ctx)
	if err != nil {
		slog.Error("failed to fetch suppliers", "err", err)
		os.Exit(1)
	}
	slog.Info("loaded suppliers", "count", len(suppliers))

	// Resolve the real team name — the leaderboard uses the team name, not the API key.
	me, err := c.GetMe(ctx)
	if err != nil {
		slog.Error("failed to fetch team info", "err", err)
		os.Exit(1)
	}
	slog.Info("team identified", "name", me.TeamName, "balance", me.Balance)

	gameState := game.New(me.TeamName, me.Balance, suppliers)

	// Populate initial map/store/zone metadata when available.
	if gs, err := c.GetGameState(ctx); err != nil {
		slog.Warn("could not fetch game state at startup", "err", err)
	} else {
		switch gs.Phase {
		case "FINISHED":
			slog.Info("game already finished — nothing to do, exiting", "phase", gs.Phase)
			os.Exit(0)
		case "AUCTION":
			slog.Warn("joined after the auction started — may miss rounds and win fewer/no stores", "phase", gs.Phase)
		case "PLAYING":
			slog.Warn("joined during PLAYING — too late for the auction, so no store; bot will spectate and no-op", "phase", gs.Phase)
		}
		details := make(map[int64]client.StoreDetail, len(gs.Stores))
		for _, st := range gs.Stores {
			if d, err := c.GetStore(ctx, st.Id); err == nil {
				details[st.Id] = *d
			}
		}
		gameState.InitWorld(gs, details)
	}

	var strat strategy.Strategy
	switch *strategyName {
	case "naive":
		cfg := strategy.Config{
			BidMultiplier: *bidMult,
			PriceMargin:   *priceMargin,
			ContractQty:   *contractQty,
			ContractDur:   *contractDur,
			MaxContracts:  *maxContracts,
		}
		strat = strategy.New(cfg, c, gameState)
	case "smart":
		cfg := strategy.SmartConfig{
			PlayingTicks:      *playingTicks,
			DemandElasticityK: *elasticityK,
			DemandPerCustomer: *demandPerCust,
			MaxContractFrac:   *maxContractFrac,
		}
		strat = strategy.NewSmart(cfg, c, gameState)
	default:
		slog.Error("unknown --strategy (expected 'smart' or 'naive')", "strategy", *strategyName)
		os.Exit(1)
	}
	slog.Info("strategy selected", "strategy", *strategyName)

	// --- Start SSE goroutine ---
	events := c.StreamEvents(ctx)

	// tickCh signals the strategy goroutine that a new tick has arrived.
	// Buffered size 1: if the strategy is still busy, we skip the current tick
	// rather than queuing up a backlog.
	tickCh := make(chan struct{}, 1)

	// finished is closed once we observe the game entering the FINISHED phase,
	// so the bot can shut itself down instead of waiting for a signal.
	// It may be closed from either the SSE dispatch goroutine or the phase
	// watchdog below, so guard the close with sync.Once.
	finished := make(chan struct{})
	var finishOnce sync.Once
	markFinished := func() { finishOnce.Do(func() { close(finished) }) }

	// SSE dispatch goroutine: apply every event to game state,
	// and signal tickCh on TickEvents.
	go func() {
		for ev := range events {
			gameState.Apply(ev)
			if ev.Tick != nil || ev.Auction != nil {
				// Non-blocking send: drop the signal if channel is full.
				select {
				case tickCh <- struct{}{}:
				default:
				}
			}
			// Once the game is over there's nothing left to do — tell main to exit.
			if ev.Tick != nil && ev.Tick.Phase == "FINISHED" {
				markFinished()
			}
		}
	}()

	// Phase watchdog: independently poll /game/state so the bot still shuts down
	// cleanly if it misses the one-shot FINISHED event (e.g. a network blip right
	// as the game ends). Belt-and-suspenders on top of the SSE FINISHED detection.
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-finished:
				return
			case <-ticker.C:
				if st, err := c.GetGameState(ctx); err == nil && st.Phase == "FINISHED" {
					slog.Info("phase watchdog detected FINISHED")
					markFinished()
					return
				}
			}
		}
	}()

	// --- Start strategy goroutine ---
	go func() {
		// 'range tickCh' receives from the channel until it is closed.
		for range tickCh {
			strat.OnTick(ctx)
		}
	}()

	// Auction timing loop: wake strategy periodically during AUCTION so late-bidding
	// snipe windows fire accurately even if no SSE auction updates arrive.
	go func() {
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-finished:
				return
			case <-ticker.C:
				snap := gameState.Snapshot()
				if snap.Phase == "AUCTION" && len(snap.ActiveAuctions) > 0 {
					select {
					case tickCh <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

	// --- Wait for shutdown ---
	// Exit when the game finishes, or when the user presses Ctrl+C (SIGINT) /
	// the process receives SIGTERM (e.g. from 'kill' or Docker stop).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-finished:
		slog.Info("game finished — disconnecting")
	case <-sigCh:
		slog.Info("shutting down")
	}
	cancel() // cancels ctx, which stops the SSE reader and strategy goroutine
}
