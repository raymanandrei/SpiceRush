# Playbot

Go bot for **The Spice Rush** with two strategies:
- **`smart` (default)**: values stores by zone population and multi-zone reach, reserves working capital, snipes late in auction rounds, sets defensive initial prices before `PLAYING`, pipelines supplier contracts without overflowing shelves, and applies anti-stockout dynamic pricing.
- **`naive`**: simple reference bot useful as a sparring partner.

Requires Go 1.22+.

1. Start the server and initialize/publish a game in **LOBBY**.
2. From the repository root, run the competitive bot (`--strategy smart` is the default):

   ```sh
   cd playbot
   go run ./cmd/bot --api-key alpha-key-0000000100000000000000
   ```

3. Optionally run a second instance with `--strategy naive` as a sparring opponent:

   ```sh
   cd playbot
   go run ./cmd/bot --strategy naive --api-key beta-key-00000000200000000000000
   ```

4. Wait until the teams show **connected (ready)** in the admin lobby, then start the auction.

For a hosted server, use `--server https://YOUR_SERVER --api-key YOUR_TEAM_KEY`. For custom game lengths (other than the local 50-tick default), pass `--playing-ticks <N>` so end-game liquidation and contract cutoffs align accurately.

The bot exits when the game finishes. Press **Ctrl+C** to stop it early.

Add `--log-level debug` for detailed logs. Show all options with:

```sh
go run ./cmd/bot --help
```
