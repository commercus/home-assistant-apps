// Package state keeps what the agent must remember across restarts: its pairing with Printstudio, its
// printers with their LAN access codes, the pieces its printers are printing, and the events Printstudio
// has not received yet. It lives in one JSON file in the data folder (/data in the Home Assistant app),
// readable by the agent only: the access codes and the agent token never leave this machine otherwise.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// DefaultServer is the Printstudio the agent pairs with unless told otherwise.
const DefaultServer = "https://printstudio.commercus.nl"

// Printer is a printer on this network, as the owner added it.
type Printer struct {
	Serial     string `json:"serial"`
	Host       string `json:"host"`
	AccessCode string `json:"accessCode"`
	Name       string `json:"name"`
	// Model is Bambu's model code (C12, N2S, …), from the printer's announcement; empty when unknown.
	Model string `json:"model,omitempty"`
}

// Job is a piece a printer was given by Printstudio, from the moment the agent starts it until its end
// has been reported.
type Job struct {
	JobID   string    `json:"jobId"`
	Printer string    `json:"printer"`
	Task    string    `json:"task"`
	Started time.Time `json:"started"`
	// Running is set once the printer reported this piece as printing: a finished state before that is
	// the previous print's.
	Running bool `json:"running"`
}

// Event is something that happened to a piece, kept until Printstudio has received it.
type Event struct {
	JobID   string `json:"jobId"`
	Printer string `json:"printer"`
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
}

// Data is everything the agent keeps.
type Data struct {
	Server    string    `json:"server"`
	AgentID   string    `json:"agentId,omitempty"`
	ShopID    string    `json:"shopId,omitempty"`
	AgentName string    `json:"agentName,omitempty"`
	Token     string    `json:"token,omitempty"`
	Printers  []Printer `json:"printers"`
	// Jobs are the pieces being printed, by printer serial.
	Jobs    map[string]Job `json:"jobs"`
	Pending []Event        `json:"pending"`
}

// Paired tells whether the agent has its token.
func (d Data) Paired() bool { return d.Token != "" }

// Printer finds a printer by its serial.
func (d Data) Printer(serial string) (Printer, bool) {
	i := slices.IndexFunc(d.Printers, func(p Printer) bool { return p.Serial == serial })
	if i < 0 {
		return Printer{}, false
	}
	return d.Printers[i], true
}

// Store is the state file, safe for concurrent use.
type Store struct {
	mu   sync.Mutex
	path string
	data Data
}

// Open reads the state file in dir, or starts empty when there is none.
func Open(dir string) (*Store, error) {
	s := &Store{path: filepath.Join(dir, "agent.json")}
	raw, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.data = Data{}
	case err != nil:
		return nil, fmt.Errorf("reading %s: %w", s.path, err)
	default:
		if err := json.Unmarshal(raw, &s.data); err != nil {
			return nil, fmt.Errorf("reading %s: %w", s.path, err)
		}
	}
	if s.data.Jobs == nil {
		s.data.Jobs = map[string]Job{}
	}
	if s.data.Server == "" {
		s.data.Server = DefaultServer
	}
	return s, nil
}

// Get returns a copy of the state.
func (s *Store) Get() Data {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.data)
}

// Update changes the state and writes it before returning; on an error the state stays as it was.
func (s *Store) Update(change func(*Data)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := clone(s.data)
	change(&next)
	if err := write(s.path, next); err != nil {
		return err
	}
	s.data = next
	return nil
}

func clone(d Data) Data {
	d.Printers = slices.Clone(d.Printers)
	d.Pending = slices.Clone(d.Pending)
	d.Jobs = maps.Clone(d.Jobs)
	if d.Jobs == nil {
		d.Jobs = map[string]Job{}
	}
	return d
}

// write replaces the file in one step, so a crash leaves the old state or the new one.
func write(path string, d Data) (err error) {
	raw, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent-*.json")
	if err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	if _, err = tmp.Write(raw); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	return nil
}
