package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Event is a discriminated union of all possible SSE event types.
// Only one field will be non-nil per event.
// Using a struct with pointer fields is idiomatic Go for sum types.
type Event struct {
	Tick      *TickEvent
	Auction   *AuctionEvent
	Market    *MarketEvent
	Contracts *ContractsEvent
	ZoneStats *ZoneStatsEvent
}

// StreamEvents opens GET /stream and sends parsed events to the returned channel.
// It reconnects automatically if the connection drops.
// The channel is closed when ctx is cancelled.
func (c *Client) StreamEvents(ctx context.Context) <-chan Event {
	// Make a buffered channel so the SSE goroutine never blocks on send
	ch := make(chan Event, 16)

	// 'go' starts a goroutine — a lightweight concurrent function.
	// This goroutine runs concurrently with the caller.
	go func() {
		defer close(ch)
		for {
			// Check if the caller has cancelled (e.g. on shutdown)
			select {
			case <-ctx.Done():
				return
			default:
			}

			if err := c.readStream(ctx, ch); err != nil {
				if ctx.Err() != nil {
					return // context cancelled, stop cleanly
				}
				slog.Warn("SSE stream error, reconnecting in 2s", "err", err)
				time.Sleep(2 * time.Second)
			}
		}
	}()

	return ch
}

// readStream opens one SSE connection and reads events until an error occurs.
func (c *Client) readStream(ctx context.Context, ch chan<- Event) error {
	url := fmt.Sprintf("%s/stream", c.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	// SSE uses Accept: text/event-stream
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Api-Key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("stream: HTTP %d", resp.StatusCode)
	}

	slog.Info("SSE stream connected")

	// SSE wire format:
	//   event: tick
	//   data: {"tick":1,...}
	//   (blank line = end of event)
	var eventName string
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()

		if line == "" {
			// Blank line resets for the next event
			eventName = ""
			continue
		}

		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}

		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			ev, err := parseEvent(eventName, data)
			if err != nil {
				slog.Debug("failed to parse event", "name", eventName, "err", err)
				continue
			}
			// Non-blocking send: if the channel is full, drop the event.
			// This prevents the SSE goroutine from backing up if strategy is slow.
			select {
			case ch <- ev:
			default:
				slog.Debug("event channel full, dropping event", "name", eventName)
			}
		}
	}

	return scanner.Err()
}

// parseEvent decodes a raw SSE data string into a typed Event.
func parseEvent(name, data string) (Event, error) {
	switch name {
	case "tick":
		var e TickEvent
		return Event{Tick: &e}, json.Unmarshal([]byte(data), &e)
	case "auction":
		var e AuctionEvent
		return Event{Auction: &e}, json.Unmarshal([]byte(data), &e)
	case "market":
		var e MarketEvent
		return Event{Market: &e}, json.Unmarshal([]byte(data), &e)
	case "contracts":
		var e ContractsEvent
		return Event{Contracts: &e}, json.Unmarshal([]byte(data), &e)
	case "zone-stats":
		var e ZoneStatsEvent
		return Event{ZoneStats: &e}, json.Unmarshal([]byte(data), &e)
	default:
		return Event{}, fmt.Errorf("unknown event: %q", name)
	}
}
