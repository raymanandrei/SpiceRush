// Package client handles all HTTP communication with the game server.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// APIError represents an HTTP >= 400 error returned by the game server.
type APIError struct {
	Method       string
	Path         string
	StatusCode   int
	Message      string `json:"error"`
	Code         string `json:"code"`
	RetryAfterMs int64  `json:"retryAfterMs"`
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s %s: HTTP %d (%s: %s)", e.Method, e.Path, e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("%s %s: HTTP %d (%s)", e.Method, e.Path, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("%s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
}

// Client sends REST requests to the game server on behalf of one team.
type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client // reuse one HTTP client for connection pooling
}

// New creates a Client for the given server URL and team API key.
func New(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		http:    &http.Client{},
	}
}

// GetSuppliers fetches the full supplier list from GET /suppliers.
// Called once at startup — the supplier list never changes during a game.
func (c *Client) GetSuppliers(ctx context.Context) ([]Supplier, error) {
	var suppliers []Supplier
	if err := c.get(ctx, "/suppliers", &suppliers); err != nil {
		return nil, err
	}
	return suppliers, nil
}

// GetMyTeamName resolves the real team name for this bot's API key via GET /teams/me.
// Called once at startup so the state can match leaderboard entries by name.
func (c *Client) GetMyTeamName(ctx context.Context) (string, error) {
	me, err := c.GetMe(ctx)
	if err != nil {
		return "", err
	}
	return me.TeamName, nil
}

// GetMe fetches the team name and current balance via GET /teams/me.
func (c *Client) GetMe(ctx context.Context) (*TeamInfo, error) {
	var result TeamInfo
	if err := c.get(ctx, "/teams/me", &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetGameState fetches the current phase and tick via GET /game/state.
func (c *Client) GetGameState(ctx context.Context) (*GameStateInfo, error) {
	var result GameStateInfo
	if err := c.get(ctx, "/game/state", &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetStore fetches store details including shelfCapacity via GET /stores/{id}.
func (c *Client) GetStore(ctx context.Context, storeId int64) (*StoreDetail, error) {
	var result StoreDetail
	if err := c.get(ctx, fmt.Sprintf("/stores/%d", storeId), &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// PlaceBid submits a bid for the current auction round via POST /auction/bid.
func (c *Client) PlaceBid(ctx context.Context, roundId, amount int64) error {
	return c.post(ctx, "/auction/bid", BidRequest{RoundId: roundId, Amount: amount})
}

// SubmitContract submits a supplier contract via POST /contracts.
func (c *Client) SubmitContract(ctx context.Context, req ContractRequest) error {
	return c.post(ctx, "/contracts", req)
}

// CancelContract cancels a queued or active contract via DELETE /contracts/{id}.
func (c *Client) CancelContract(ctx context.Context, contractId int64) error {
	return c.sendJSON(ctx, http.MethodDelete, fmt.Sprintf("/contracts/%d", contractId), nil)
}

// SetPricing sets the shelf price for one product/quality slot via PUT /stores/{id}/pricing.
func (c *Client) SetPricing(ctx context.Context, storeId int64, req PricingRequest) error {
	return c.put(ctx, fmt.Sprintf("/stores/%d/pricing", storeId), req)
}

// --- internal helpers ---

func parseAPIError(method, path string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	apiErr := &APIError{
		Method:     method,
		Path:       path,
		StatusCode: resp.StatusCode,
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, apiErr)
	}
	return apiErr
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return parseAPIError(http.MethodGet, path, resp)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) post(ctx context.Context, path string, body any) error {
	return c.sendJSON(ctx, http.MethodPost, path, body)
}

func (c *Client) put(ctx context.Context, path string, body any) error {
	return c.sendJSON(ctx, http.MethodPut, path, body)
}

func (c *Client) sendJSON(ctx context.Context, method, path string, body any) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return parseAPIError(method, path, resp)
	}
	return nil
}
