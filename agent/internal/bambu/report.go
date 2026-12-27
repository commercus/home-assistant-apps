package bambu

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/commercus/home-assistant-apps/agent/internal/driver"
)

// ExternalSlot is the external spool's slot in ams_mapping. A printer with two nozzles has two holders:
// 254 feeds nozzle 1 and 255 nozzle 0 (Bambu Studio's VIRTUAL_TRAY_DEPUTY_ID and VIRTUAL_TRAY_MAIN_ID).
const ExternalSlot = 254

// secondExternalSlot is the holder of nozzle 0 on a printer with two nozzles, and the only one on a
// printer with one nozzle that reports its holder as `vir_slot`.
const secondExternalSlot = 255

// report is the part of a printer's `print` report the agent reads. The P1 and A1 series send only what
// changed, so a report is merged into the last one: a field that is absent keeps its value.
type report struct {
	GcodeState    *string    `json:"gcode_state"`
	Percent       *int       `json:"mc_percent"`
	RemainingTime *int       `json:"mc_remaining_time"`
	PrintError    *int       `json:"print_error"`
	SubtaskName   *string    `json:"subtask_name"`
	Ams           *amsReport `json:"ams"`
	VtTray        *tray      `json:"vt_tray"`
	VirSlot       *[]tray    `json:"vir_slot"`
	Fun           fun        `json:"fun"`
	Command       string     `json:"command"`
	Result        string     `json:"result"`
	Reason        string     `json:"reason"`
	SequenceID    string     `json:"sequence_id"`
}

// fun is the printer's flags of what it can do, in hexadecimal text. The P1 series does not send them.
type fun string

// UnmarshalJSON takes anything but text as absent: an unexpected value must not cost the rest of the report.
func (f *fun) UnmarshalJSON(raw []byte) error {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		*f = fun(s)
	}
	return nil
}

// signatureRequired is the flag of a printer that takes only commands signed by Bambu's own software. It is not
// documented by Bambu: ha-bambulab reads it so (MQTT_SIGNATURE_REQUIRED), and on a P2S and an H2C it is the one
// flag that Developer Mode changes.
const signatureRequired = 1 << 29

// developerMode is whether Developer Mode is on: nil when the printer does not say.
func (f fun) developerMode() *bool {
	flags, err := strconv.ParseUint(string(f), 16, 64)
	if err != nil {
		return nil
	}
	on := flags&signatureRequired == 0
	return &on
}

type amsReport struct {
	Ams []amsUnit `json:"ams"`
}

type amsUnit struct {
	ID string `json:"id"`
	// Info holds the unit's flags, in hexadecimal; bits 8 to 11 are the nozzle it feeds.
	Info string `json:"info"`
	Tray []tray `json:"tray"`
}

type tray struct {
	ID     string `json:"id"`
	Type   string `json:"tray_type"`
	Colour string `json:"tray_color"`
	Remain *int   `json:"remain"`
}

// merge takes what a new report says into the last one.
func (r *report) merge(next report) {
	if next.GcodeState != nil {
		r.GcodeState = next.GcodeState
	}
	if next.Percent != nil {
		r.Percent = next.Percent
	}
	if next.RemainingTime != nil {
		r.RemainingTime = next.RemainingTime
	}
	if next.PrintError != nil {
		r.PrintError = next.PrintError
	}
	if next.SubtaskName != nil {
		r.SubtaskName = next.SubtaskName
	}
	if next.Ams != nil && next.Ams.Ams != nil {
		r.Ams = next.Ams
	}
	if next.VtTray != nil {
		r.VtTray = next.VtTray
	}
	if next.VirSlot != nil {
		r.VirSlot = next.VirSlot
	}
	if next.Fun != "" {
		r.Fun = next.Fun
	}
}

// parse reads a message on the report topic; ok is false for one without a `print` part.
func parse(payload []byte) (report, bool, error) {
	var msg struct {
		Print *report `json:"print"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return report{}, false, fmt.Errorf("reading the printer's report: %w", err)
	}
	if msg.Print == nil {
		return report{}, false, nil
	}
	return *msg.Print, true, nil
}

// status is a merged report in Printstudio's words.
func (r report) status() driver.Status {
	s := driver.Status{State: state(r.GcodeState), Trays: r.trays(), DeveloperMode: r.Fun.developerMode()}
	if s.State == driver.Printing || s.State == driver.Paused || s.State == driver.Preparing {
		s.Progress = r.Percent
		s.RemainingMinutes = r.RemainingTime
	}
	if r.PrintError != nil && *r.PrintError != 0 {
		s.Error = fmt.Sprintf("Printerfout %08X", uint32(*r.PrintError))
	}
	if r.SubtaskName != nil {
		s.Task = *r.SubtaskName
	}
	return s
}

func state(gcode *string) driver.State {
	if gcode == nil {
		return driver.Idle
	}
	switch strings.ToUpper(*gcode) {
	case "PREPARE", "SLICING", "INIT":
		return driver.Preparing
	case "RUNNING":
		return driver.Printing
	case "PAUSE":
		return driver.Paused
	case "FINISH":
		return driver.Finished
	case "FAILED":
		return driver.Failed
	default:
		return driver.Idle
	}
}

// trays are the spools loaded: the AMS units' trays, then the external spool(s).
func (r report) trays() []driver.Tray {
	var out []driver.Tray
	if r.Ams != nil {
		for _, unit := range r.Ams.Ams {
			unitID, err := strconv.Atoi(unit.ID)
			if err != nil {
				continue
			}
			for _, t := range unit.Tray {
				trayID, err := strconv.Atoi(t.ID)
				if err != nil {
					continue
				}
				if tr, ok := t.loaded(slot(unitID, trayID)); ok {
					tr.Nozzle = unit.nozzle()
					out = append(out, tr)
				}
			}
		}
	}
	externals := []tray{}
	if r.VirSlot != nil {
		externals = *r.VirSlot
	} else if r.VtTray != nil {
		externals = []tray{*r.VtTray}
	}
	for _, t := range externals {
		id, err := strconv.Atoi(t.ID)
		if err != nil {
			id = ExternalSlot
		}
		if tr, ok := t.loaded(id); ok {
			nozzle := 0
			if id == ExternalSlot && r.twoNozzles() {
				nozzle = 1
			}
			tr.Nozzle = &nozzle
			out = append(out, tr)
		}
	}
	return out
}

// twoNozzles says whether the printer has two nozzles: then it reports a spool holder for each, loaded or not.
func (r report) twoNozzles() bool { return r.VirSlot != nil && len(*r.VirSlot) > 1 }

// noNozzle is what a unit's flags say when it is bound to no nozzle.
const noNozzle = 0xE

// nozzle is the nozzle the unit feeds, by the printer's own number: 0 on a printer with one. Nil when the
// printer does not say which.
func (u amsUnit) nozzle() *int {
	n := 0
	if u.Info != "" {
		flags, err := strconv.ParseUint(u.Info, 16, 64)
		if err != nil {
			return nil
		}
		n = int(flags >> 8 & 0xF)
		if n == noNozzle {
			return nil
		}
	}
	return &n
}

// slot numbers a tray as ams_mapping does: unit × 4 + tray for an AMS or AMS 2 Pro (units 0–3); an AMS
// HT, which holds one spool, by its own unit id (128 and up).
func slot(unit, tray int) int {
	if unit >= 128 {
		return unit
	}
	return unit*4 + tray
}

func (t tray) loaded(slot int) (driver.Tray, bool) {
	if t.Type == "" {
		return driver.Tray{}, false
	}
	colour := strings.ToUpper(t.Colour)
	if len(colour) >= 6 {
		colour = "#" + colour[:6]
	}
	tr := driver.Tray{Slot: slot, Type: t.Type, Colour: colour}
	if t.Remain != nil && *t.Remain >= 0 && *t.Remain <= 100 {
		tr.Remaining = t.Remain
	}
	return tr, true
}
