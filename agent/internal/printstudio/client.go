// Package printstudio is the agent's side of Printstudio's agent API (/agent/v1): pairing with the owner's
// code, the sync call every few seconds, and a piece's file. The agent always calls out, over HTTPS, so it
// needs no open port.
package printstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Tray is a spool, as the sync call reports it.
type Tray struct {
	Slot      int    `json:"slot"`
	Type      string `json:"type"`
	Colour    string `json:"colour"`
	Remaining *int   `json:"remaining,omitempty"`
	// Nozzle is the nozzle the spool feeds, by the printer's own number; absent when not known.
	Nozzle *int `json:"nozzle,omitempty"`
}

// PrinterReport is a printer as it is now.
type PrinterReport struct {
	Serial           string `json:"serial"`
	Driver           string `json:"driver"`
	Model            string `json:"model,omitempty"`
	Name             string `json:"name,omitempty"`
	State            string `json:"state"`
	Progress         *int   `json:"progress,omitempty"`
	RemainingMinutes *int   `json:"remainingMinutes,omitempty"`
	Trays            []Tray `json:"trays"`
	Error            string `json:"error,omitempty"`
	// DeveloperMode is whether the printer takes a print from the agent; absent when it does not say.
	DeveloperMode *bool `json:"developerMode,omitempty"`
}

// JobEvent is what happened to a piece: STARTED, FINISHED, FAILED or CANCELLED.
type JobEvent struct {
	JobID   string `json:"jobId"`
	Printer string `json:"printer"`
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
}

// SyncRequest is the agent's printers and what happened since its last call.
type SyncRequest struct {
	Version  string          `json:"version"`
	Printers []PrinterReport `json:"printers"`
	Events   []JobEvent      `json:"events"`
}

// Command is what a printer is to do: START a piece, or CANCEL one.
type Command struct {
	Type       string `json:"type"`
	JobID      string `json:"jobId"`
	Printer    string `json:"printer"`
	FileURL    string `json:"fileUrl,omitempty"`
	FileName   string `json:"fileName,omitempty"`
	Plate      int    `json:"plate,omitempty"`
	AmsMapping []int  `json:"amsMapping,omitempty"`
	UseAms     bool   `json:"useAms,omitempty"`
}

// SyncResponse is what the printers are to do, and when to call again.
type SyncResponse struct {
	Commands    []Command `json:"commands"`
	PollSeconds int       `json:"pollSeconds"`
}

// Pairing is the agent's identity once paired.
type Pairing struct {
	AgentID string `json:"agentId"`
	ShopID  string `json:"shopId"`
	Name    string `json:"name"`
	Token   string `json:"token"`
}

// Problem is Printstudio's refusal, in its own words.
type Problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

func (p *Problem) Error() string {
	if p.Detail != "" {
		return p.Detail
	}
	return fmt.Sprintf("Printstudio answered %d", p.Status)
}

// Unauthorized tells whether Printstudio no longer knows the agent's token: it was revoked.
func Unauthorized(err error) bool {
	var p *Problem
	return errors.As(err, &p) && p.Status == http.StatusUnauthorized
}

// Client calls one Printstudio.
type Client struct {
	Server  string
	Version string
	HTTP    *http.Client
}

// New is a client for server.
func New(server, version string) *Client {
	return &Client{Server: strings.TrimRight(server, "/"), Version: version, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Pair trades the owner's code for the agent's token.
func (c *Client) Pair(ctx context.Context, code string) (Pairing, error) {
	var out Pairing
	err := c.call(ctx, "", http.MethodPost, "/agent/v1/pair", map[string]string{"code": code, "version": c.Version}, &out)
	return out, err
}

// Sync reports the printers and events and gets the commands.
func (c *Client) Sync(ctx context.Context, token string, req SyncRequest) (SyncResponse, error) {
	req.Version = c.Version
	var out SyncResponse
	err := c.call(ctx, token, http.MethodPost, "/agent/v1/sync", req, &out)
	return out, err
}

// File opens a piece's file; fileURL is as the START command gave it, relative to the server.
func (c *Client) File(ctx context.Context, token, fileURL string) (io.ReadCloser, int64, error) {
	target, err := c.resolve(fileURL)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// A file can be tens of MB: the client's timeout would cut it off, ctx bounds it instead.
	client := *c.HTTP
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, 0, problem(resp)
	}
	return resp.Body, resp.ContentLength, nil
}

// resolve keeps a file URL on the server the agent is paired with: the token is never sent elsewhere.
func (c *Client) resolve(fileURL string) (string, error) {
	base, err := url.Parse(c.Server + "/")
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(fileURL)
	if err != nil {
		return "", err
	}
	target := base.ResolveReference(ref)
	if target.Scheme != base.Scheme || target.Host != base.Host {
		return "", fmt.Errorf("file URL %q is not on %s", fileURL, c.Server)
	}
	return target.String(), nil
}

func (c *Client) call(ctx context.Context, token, method, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return problem(resp)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func problem(resp *http.Response) error {
	p := &Problem{Status: resp.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = json.Unmarshal(raw, p)
	p.Status = resp.StatusCode
	return p
}
