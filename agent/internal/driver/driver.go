// Package driver is what the agent needs of a printer, whatever its brand: its state, a print started
// from a sliced file, and a stop. Bambu Lab's is in package bambu; PrusaLink can follow behind the same
// interface.
package driver

import (
	"context"
	"io"
)

// State is a printer's state, in Printstudio's words.
type State string

const (
	Idle      State = "IDLE"
	Preparing State = "PREPARING"
	Printing  State = "PRINTING"
	Paused    State = "PAUSED"
	Finished  State = "FINISHED"
	Failed    State = "FAILED"
	Offline   State = "OFFLINE"
)

// Tray is a spool the printer has. Slot is numbered as Bambu's ams_mapping numbers them: AMS unit × 4 +
// tray, from 0; 254 (and 255 on a printer with two nozzles) for the external spool. Colour is #RRGGBB.
// Nozzle is the nozzle it feeds, by the printer's own number; nil when not known.
type Tray struct {
	Slot      int    `json:"slot"`
	Type      string `json:"type"`
	Colour    string `json:"colour"`
	Remaining *int   `json:"remaining,omitempty"`
	Nozzle    *int   `json:"nozzle,omitempty"`
}

// Status is a printer as it is now.
type Status struct {
	State            State
	Progress         *int
	RemainingMinutes *int
	Trays            []Tray
	// Error is the printer's own error, when it has one.
	Error string
	// Task is the name of the print it runs or ran last, as it was started.
	Task string
	// DeveloperMode is whether the printer takes a print from software other than its maker's; nil when it
	// does not say.
	DeveloperMode *bool
}

// Print is a sliced file to print.
type Print struct {
	// Name is the file's name on the printer; without its extension it is the print's task name.
	Name string
	File io.Reader
	Size int64
	// Plate is the plate of the file to print, from 1.
	Plate int
	// AmsMapping is the tray for each of the file's filaments, by filament id from 1; -1 for one the plate
	// does not use.
	AmsMapping []int
	UseAms     bool
}

// Driver drives one printer.
type Driver interface {
	// Status is the printer's last known state; Offline while it cannot be reached.
	Status() Status
	// Start uploads the file and starts it.
	Start(ctx context.Context, p Print) error
	// Stop stops what the printer is printing.
	Stop(ctx context.Context) error
	// Close disconnects.
	Close()
}
