// Package agent is the loop between Printstudio and the printers: every few seconds it reports the
// printers' state and what happened to their pieces, and carries out what Printstudio answers.
//
// Printstudio decides which piece goes to which printer and sends START until the agent reports the piece
// STARTED (or FAILED), and CANCEL for a piece that is to stop; for a piece the agent does not have, the
// agent answers CANCELLED. The agent follows a started piece on its printer until it ends, and reports
// FINISHED or FAILED. Events are kept in the state file until Printstudio has them, so a restart or an
// outage loses none.
package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/commercus/home-assistant-apps/agent/internal/driver"
	"github.com/commercus/home-assistant-apps/agent/internal/printstudio"
	"github.com/commercus/home-assistant-apps/agent/internal/state"
)

const (
	defaultPoll = 5 * time.Second
	// notStarted is how long a started piece may take to show up as printing before it is given up.
	notStarted = 15 * time.Minute
	// maxPending bounds the events kept while Printstudio cannot be reached.
	maxPending = 500
	// fileTimeout bounds fetching a piece's file and sending it to the printer.
	fileTimeout = 10 * time.Minute
)

// Driver makes the driver for a printer.
type Driver func(state.Printer) driver.Driver

// Agent connects the printers to Printstudio.
type Agent struct {
	store     *state.Store
	newDriver Driver
	newClient func(server string) *printstudio.Client
	log       *slog.Logger

	mu       sync.Mutex
	drivers  map[string]driver.Driver
	configs  map[string]state.Printer
	starting map[string]string // printer serial → job id being started
	lastSync time.Time
	lastErr  string
	wake     chan struct{}
}

// New is an agent on store's state.
func New(store *state.Store, version string, newDriver Driver, log *slog.Logger) *Agent {
	return &Agent{
		store:     store,
		newDriver: newDriver,
		newClient: func(server string) *printstudio.Client { return printstudio.New(server, version) },
		log:       log,
		drivers:   map[string]driver.Driver{},
		configs:   map[string]state.Printer{},
		starting:  map[string]string{},
		wake:      make(chan struct{}, 1),
	}
}

// Wake makes the loop call Printstudio now, after a change.
func (a *Agent) Wake() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Run calls Printstudio until ctx ends.
func (a *Agent) Run(ctx context.Context) {
	defer a.closeDrivers()
	for {
		poll := a.Sync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		case <-time.After(poll):
		}
	}
}

// Status is the agent as its page shows it.
type Status struct {
	Paired   bool
	Server   string
	Name     string
	LastSync time.Time
	LastErr  string
	Printers []PrinterStatus
}

// PrinterStatus is a printer as the page shows it.
type PrinterStatus struct {
	state.Printer
	driver.Status
	Job string
}

// Status reads the agent's state for its page.
func (a *Agent) Status() Status {
	d := a.store.Get()
	a.mu.Lock()
	defer a.mu.Unlock()
	s := Status{Paired: d.Paired(), Server: d.Server, Name: d.AgentName, LastSync: a.lastSync, LastErr: a.lastErr}
	for _, p := range d.Printers {
		ps := PrinterStatus{Printer: p, Status: driver.Status{State: driver.Offline}}
		if drv, ok := a.drivers[p.Serial]; ok {
			ps.Status = drv.Status()
		}
		if job, ok := d.Jobs[p.Serial]; ok {
			ps.Job = job.JobID
		}
		ps.AccessCode = ""
		s.Printers = append(s.Printers, ps)
	}
	return s
}

// Sync is one round: follow the pieces, report, carry out the commands. It returns when to call again.
func (a *Agent) Sync(ctx context.Context) time.Duration {
	d := a.store.Get()
	a.connect(d.Printers)
	if !d.Paired() {
		return defaultPoll
	}
	if err := a.follow(); err != nil {
		a.fail("de status bewaren", err)
		return defaultPoll
	}
	d = a.store.Get()
	sent := slices.Clone(d.Pending)
	req := printstudio.SyncRequest{Printers: a.reports(d), Events: make([]printstudio.JobEvent, 0, len(sent))}
	for _, e := range sent {
		req.Events = append(req.Events, printstudio.JobEvent{JobID: e.JobID, Printer: e.Printer, Type: e.Type, Message: e.Message})
	}
	client := a.newClient(d.Server)
	resp, err := client.Sync(ctx, d.Token, req)
	if err != nil {
		if printstudio.Unauthorized(err) {
			a.log.Warn("Printstudio no longer knows this agent: it was disconnected")
			_ = a.store.Update(func(d *state.Data) { d.Token, d.AgentID, d.ShopID = "", "", "" })
			a.fail("koppelen", fmt.Errorf("deze agent is in Printstudio ontkoppeld; koppel hem opnieuw"))
			return defaultPoll
		}
		a.fail("Printstudio bereiken", err)
		return defaultPoll
	}
	if err := a.store.Update(func(d *state.Data) { d.Pending = delivered(d.Pending, sent) }); err != nil {
		a.fail("de status bewaren", err)
	}
	a.mu.Lock()
	a.lastSync, a.lastErr = time.Now(), ""
	a.mu.Unlock()
	for _, cmd := range resp.Commands {
		a.carryOut(ctx, client, d.Token, cmd)
	}
	if resp.PollSeconds > 0 {
		return time.Duration(resp.PollSeconds) * time.Second
	}
	return defaultPoll
}

func (a *Agent) fail(what string, err error) {
	a.log.Warn("cannot "+what, "error", err)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastErr = err.Error()
}

// delivered drops the events Printstudio received: the first ones, as they were sent; events added since
// stay.
func delivered(pending, sent []state.Event) []state.Event {
	n := 0
	for n < len(sent) && n < len(pending) && pending[n] == sent[n] {
		n++
	}
	return slices.Clone(pending[n:])
}

// connect keeps a driver per printer, and renews it when the owner changed the printer.
func (a *Agent) connect(printers []state.Printer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	wanted := map[string]state.Printer{}
	for _, p := range printers {
		wanted[p.Serial] = p
	}
	for serial, drv := range a.drivers {
		if p, ok := wanted[serial]; !ok || p != a.configs[serial] {
			drv.Close()
			delete(a.drivers, serial)
			delete(a.configs, serial)
		}
	}
	for serial, p := range wanted {
		if _, ok := a.drivers[serial]; !ok {
			a.drivers[serial] = a.newDriver(p)
			a.configs[serial] = p
		}
	}
}

func (a *Agent) closeDrivers() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for serial, drv := range a.drivers {
		drv.Close()
		delete(a.drivers, serial)
	}
}

func (a *Agent) driver(serial string) (driver.Driver, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	drv, ok := a.drivers[serial]
	return drv, ok
}

// follow watches each started piece on its printer, and records its end as an event.
func (a *Agent) follow() error {
	return a.store.Update(func(d *state.Data) {
		for serial, job := range d.Jobs {
			drv, ok := a.driver(serial)
			if !ok {
				continue
			}
			s := drv.Status()
			ours := s.Task == job.Task
			switch {
			case s.State == driver.Offline:
			case ours && (s.State == driver.Printing || s.State == driver.Preparing || s.State == driver.Paused):
				job.Running = true
				d.Jobs[serial] = job
			case ours && job.Running && s.State == driver.Finished:
				d.Pending = appendEvent(d.Pending, job, "FINISHED", "")
				delete(d.Jobs, serial)
			case ours && job.Running && s.State == driver.Failed:
				d.Pending = appendEvent(d.Pending, job, "FAILED", orDefault(s.Error, "De print is op de printer mislukt of gestopt"))
				delete(d.Jobs, serial)
			case job.Running && (s.State == driver.Idle || !ours):
				d.Pending = appendEvent(d.Pending, job, "FAILED", "De print is op de printer gestopt")
				delete(d.Jobs, serial)
			case !job.Running && time.Since(job.Started) > notStarted:
				d.Pending = appendEvent(d.Pending, job, "FAILED", "De printer is niet aan de print begonnen")
				delete(d.Jobs, serial)
			}
		}
	})
}

func orDefault(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func appendEvent(pending []state.Event, job state.Job, kind, message string) []state.Event {
	e := state.Event{JobID: job.JobID, Printer: job.Printer, Type: kind, Message: message}
	if slices.Contains(pending, e) {
		return pending
	}
	pending = append(pending, e)
	if len(pending) > maxPending {
		pending = pending[len(pending)-maxPending:]
	}
	return pending
}

func (a *Agent) reports(d state.Data) []printstudio.PrinterReport {
	out := make([]printstudio.PrinterReport, 0, len(d.Printers))
	for _, p := range d.Printers {
		drv, ok := a.driver(p.Serial)
		if !ok {
			continue
		}
		s := drv.Status()
		r := printstudio.PrinterReport{
			Serial: p.Serial, Driver: "bambu", Model: p.Model, Name: p.Name, State: string(s.State),
			Progress: s.Progress, RemainingMinutes: s.RemainingMinutes, Error: s.Error, Trays: []printstudio.Tray{},
			DeveloperMode: s.DeveloperMode,
		}
		for _, t := range s.Trays {
			r.Trays = append(r.Trays, printstudio.Tray{Slot: t.Slot, Type: t.Type, Colour: t.Colour, Remaining: t.Remaining, Nozzle: t.Nozzle})
		}
		out = append(out, r)
	}
	return out
}

func (a *Agent) carryOut(ctx context.Context, client *printstudio.Client, token string, cmd printstudio.Command) {
	d := a.store.Get()
	a.mu.Lock()
	startingJob, busy := a.starting[cmd.Printer]
	a.mu.Unlock()
	switch cmd.Type {
	case "START":
		if job, ok := d.Jobs[cmd.Printer]; (ok && job.JobID == cmd.JobID) || busy {
			return // started already, or being started
		}
		drv, ok := a.driver(cmd.Printer)
		if !ok {
			a.record(state.Job{JobID: cmd.JobID, Printer: cmd.Printer}, "FAILED", "Deze printer is niet (meer) aan de agent toegevoegd")
			return
		}
		a.mu.Lock()
		a.starting[cmd.Printer] = cmd.JobID
		a.mu.Unlock()
		go a.start(ctx, client, token, drv, cmd)
	case "CANCEL":
		if busy && startingJob == cmd.JobID {
			return // answered once the start is done
		}
		job, ok := d.Jobs[cmd.Printer]
		if ok && job.JobID == cmd.JobID {
			if drv, has := a.driver(cmd.Printer); has {
				if err := drv.Stop(ctx); err != nil {
					a.log.Warn("cannot stop the print", "printer", cmd.Printer, "job", cmd.JobID, "error", err)
					return // tried again at the next CANCEL
				}
			}
		}
		_ = a.store.Update(func(d *state.Data) {
			if j, has := d.Jobs[cmd.Printer]; has && j.JobID == cmd.JobID {
				delete(d.Jobs, cmd.Printer)
			}
			d.Pending = appendEvent(d.Pending, state.Job{JobID: cmd.JobID, Printer: cmd.Printer}, "CANCELLED", "")
		})
		a.Wake()
	}
}

// start fetches the piece's file and starts it on its printer, then reports STARTED or FAILED.
func (a *Agent) start(ctx context.Context, client *printstudio.Client, token string, drv driver.Driver, cmd printstudio.Command) {
	defer func() {
		a.mu.Lock()
		delete(a.starting, cmd.Printer)
		a.mu.Unlock()
		a.Wake()
	}()
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	name := cmd.FileName
	if name == "" {
		name = "printstudio-" + cmd.JobID[:min(8, len(cmd.JobID))] + ".gcode.3mf"
	}
	job := state.Job{JobID: cmd.JobID, Printer: cmd.Printer, Task: taskOf(name), Started: time.Now()}
	log := a.log.With("printer", cmd.Printer, "job", cmd.JobID)
	file, size, err := client.File(ctx, token, cmd.FileURL)
	if err != nil {
		log.Warn("cannot fetch the file", "error", err)
		a.record(job, "FAILED", "Het printbestand ophalen lukte niet: "+err.Error())
		return
	}
	defer file.Close()
	err = drv.Start(ctx, driver.Print{
		Name: name, File: file, Size: size, Plate: max(cmd.Plate, 1), AmsMapping: cmd.AmsMapping, UseAms: cmd.UseAms,
	})
	if err != nil {
		log.Warn("cannot start the print", "error", err)
		a.record(job, "FAILED", err.Error())
		return
	}
	log.Info("print started")
	if err := a.store.Update(func(d *state.Data) {
		d.Jobs[cmd.Printer] = job
		d.Pending = appendEvent(d.Pending, job, "STARTED", "")
	}); err != nil {
		a.fail("de status bewaren", err)
	}
}

func (a *Agent) record(job state.Job, kind, message string) {
	if err := a.store.Update(func(d *state.Data) { d.Pending = appendEvent(d.Pending, job, kind, message) }); err != nil {
		a.fail("de status bewaren", err)
	}
	a.Wake()
}

// taskOf is the print's name on the printer: the file's name without its extensions.
func taskOf(name string) string {
	for _, ext := range []string{".3mf", ".gcode"} {
		if len(name) > len(ext) && name[len(name)-len(ext):] == ext {
			name = name[:len(name)-len(ext)]
		}
	}
	return name
}

// Pair trades the owner's code for this agent's token, with the Printstudio at server.
func (a *Agent) Pair(ctx context.Context, server, code string) error {
	pairing, err := a.newClient(server).Pair(ctx, code)
	if err != nil {
		return err
	}
	if err := a.store.Update(func(d *state.Data) {
		d.Server, d.Token, d.AgentID, d.ShopID, d.AgentName = server, pairing.Token, pairing.AgentID, pairing.ShopID, pairing.Name
		d.Jobs, d.Pending = map[string]state.Job{}, nil
	}); err != nil {
		return err
	}
	a.Wake()
	return nil
}

// Unpair forgets the token; Printstudio keeps the agent until the owner removes it there.
func (a *Agent) Unpair() error {
	return a.store.Update(func(d *state.Data) {
		d.Token, d.AgentID, d.ShopID, d.AgentName = "", "", "", ""
		d.Jobs, d.Pending = map[string]state.Job{}, nil
	})
}
