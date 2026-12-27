package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/commercus/home-assistant-apps/agent/internal/driver"
	"github.com/commercus/home-assistant-apps/agent/internal/printstudio"
	"github.com/commercus/home-assistant-apps/agent/internal/state"
)

const (
	serial = "01P00A000000001"
	token  = "psa_secret"
	jobID  = "7d1c2a6e-0000-4000-8000-000000000001"
)

// fakeStudio is Printstudio's agent API: it records what the agent reports and answers with the commands
// a test sets.
type fakeStudio struct {
	mu       sync.Mutex
	syncs    []printstudio.SyncRequest
	commands []printstudio.Command
	revoked  bool
	files    int
}

func (f *fakeStudio) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/v1/pair", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Code string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Code != "ABCD2345" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"status":404,"code":"BAD_CODE","detail":"Deze koppelcode bestaat niet of is verlopen"}`)
			return
		}
		_, _ = io.WriteString(w, `{"agentId":"a1","shopId":"s1","name":"Werkplaats","token":"`+token+`"}`)
	})
	mux.HandleFunc("POST /agent/v1/sync", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+token || f.revoked {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req printstudio.SyncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("unreadable sync: %v", err)
		}
		f.syncs = append(f.syncs, req)
		_ = json.NewEncoder(w).Encode(printstudio.SyncResponse{Commands: f.commands, PollSeconds: 5})
	})
	mux.HandleFunc("GET /agent/v1/jobs/{id}/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.files++
		f.mu.Unlock()
		_, _ = io.WriteString(w, "sliced "+r.PathValue("id"))
	})
	return mux
}

func (f *fakeStudio) set(commands ...printstudio.Command) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = commands
}

func (f *fakeStudio) events() []printstudio.JobEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []printstudio.JobEvent
	for _, s := range f.syncs {
		out = append(out, s.Events...)
	}
	return out
}

func (f *fakeStudio) last() printstudio.SyncRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.syncs[len(f.syncs)-1]
}

// fakeDriver is a printer the test moves through its states.
type fakeDriver struct {
	mu      sync.Mutex
	status  driver.Status
	started []driver.Print
	content []string
	stopped int
	fail    error
}

func (d *fakeDriver) Status() driver.Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status
}

func (d *fakeDriver) Start(_ context.Context, p driver.Print) error {
	raw, _ := io.ReadAll(p.File)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail != nil {
		return d.fail
	}
	d.started = append(d.started, p)
	d.content = append(d.content, string(raw))
	return nil
}

func (d *fakeDriver) Stop(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped++
	d.status.State = driver.Failed
	return nil
}

func (d *fakeDriver) Close() {}

func (d *fakeDriver) set(s driver.State, task string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.status.State, d.status.Task = s, task
}

type setup struct {
	studio *fakeStudio
	drv    *fakeDriver
	agent  *Agent
	store  *state.Store
}

func newSetup(t *testing.T) *setup {
	t.Helper()
	studio := &fakeStudio{}
	srv := httptest.NewTLSServer(studio.handler(t))
	t.Cleanup(srv.Close)
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	drv := &fakeDriver{status: driver.Status{
		State: driver.Idle,
		Trays: []driver.Tray{{Slot: 0, Type: "PLA", Colour: "#FFFFFF"}},
	}}
	a := New(store, "test", func(state.Printer) driver.Driver { return drv }, slog.New(slog.DiscardHandler))
	a.newClient = func(server string) *printstudio.Client {
		c := printstudio.New(server, "test")
		c.HTTP = srv.Client()
		return c
	}
	if err := store.Update(func(d *state.Data) {
		d.Server = srv.URL
		d.Printers = []state.Printer{{Serial: serial, Host: "192.168.1.50", AccessCode: "12345678", Name: "X2D", Model: "N6"}}
	}); err != nil {
		t.Fatal(err)
	}
	return &setup{studio: studio, drv: drv, agent: a, store: store}
}

func (s *setup) pair(t *testing.T) {
	t.Helper()
	if err := s.agent.Pair(context.Background(), s.store.Get().Server, "ABCD2345"); err != nil {
		t.Fatal(err)
	}
}

func (s *setup) sync(t *testing.T) {
	t.Helper()
	s.agent.Sync(context.Background())
}

// settle waits for a start running in the background.
func (s *setup) settle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.agent.mu.Lock()
		busy := len(s.agent.starting)
		s.agent.mu.Unlock()
		if busy == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("start did not finish")
}

func types(events []printstudio.JobEvent) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

func start() printstudio.Command {
	return printstudio.Command{
		Type: "START", JobID: jobID, Printer: serial, FileURL: "/agent/v1/jobs/" + jobID + "/file",
		FileName: "printstudio-7d1c2a6e.gcode.3mf", Plate: 2, AmsMapping: []int{0}, UseAms: true,
	}
}

func TestPairing(t *testing.T) {
	s := newSetup(t)
	err := s.agent.Pair(context.Background(), s.store.Get().Server, "WRONG")
	if err == nil || !strings.Contains(err.Error(), "koppelcode") {
		t.Fatalf("err = %v", err)
	}
	s.sync(t)
	if len(s.studio.syncs) != 0 {
		t.Fatal("an agent without a token called sync")
	}
	s.pair(t)
	if d := s.store.Get(); d.Token != token || d.AgentName != "Werkplaats" {
		t.Fatalf("state = %+v", d)
	}
	s.sync(t)
	r := s.studio.last()
	if r.Version != "test" || len(r.Printers) != 1 {
		t.Fatalf("sync = %+v", r)
	}
	p := r.Printers[0]
	if p.Serial != serial || p.Model != "N6" || p.State != "IDLE" || p.Driver != "bambu" || len(p.Trays) != 1 {
		t.Fatalf("printer = %+v", p)
	}
	if p.DeveloperMode != nil {
		t.Fatal("says of Developer Mode what the printer does not")
	}
	off := false
	s.drv.mu.Lock()
	s.drv.status.DeveloperMode = &off
	s.drv.mu.Unlock()
	s.sync(t)
	if on := s.studio.last().Printers[0].DeveloperMode; on == nil || *on {
		t.Fatalf("Developer Mode = %v", on)
	}
}

func TestPrintFromStartToFinish(t *testing.T) {
	s := newSetup(t)
	s.pair(t)
	s.studio.set(start())
	s.sync(t)
	s.settle(t)
	if len(s.drv.started) != 1 {
		t.Fatalf("started %d", len(s.drv.started))
	}
	p := s.drv.started[0]
	if p.Name != "printstudio-7d1c2a6e.gcode.3mf" || p.Plate != 2 || !p.UseAms || !slices.Equal(p.AmsMapping, []int{0}) {
		t.Fatalf("print = %+v", p)
	}
	if s.drv.content[0] != "sliced "+jobID {
		t.Fatalf("file = %q", s.drv.content[0])
	}

	// Printstudio sends START until it has STARTED: the agent starts it once.
	s.sync(t)
	s.settle(t)
	if len(s.drv.started) != 1 || s.studio.files != 1 {
		t.Fatalf("started %d times, fetched %d", len(s.drv.started), s.studio.files)
	}
	if got := types(s.studio.events()); !slices.Equal(got, []string{"STARTED"}) {
		t.Fatalf("events = %v", got)
	}
	s.studio.set()

	// The previous print's finished state is not this one's end.
	s.drv.set(driver.Finished, "older")
	s.sync(t)
	s.drv.set(driver.Preparing, "printstudio-7d1c2a6e")
	s.sync(t)
	s.drv.set(driver.Printing, "printstudio-7d1c2a6e")
	s.sync(t)
	if got := types(s.studio.events()); !slices.Equal(got, []string{"STARTED"}) {
		t.Fatalf("events = %v", got)
	}
	s.drv.set(driver.Finished, "printstudio-7d1c2a6e")
	s.sync(t)
	s.sync(t)
	events := s.studio.events()
	if got := types(events); !slices.Equal(got, []string{"STARTED", "FINISHED"}) {
		t.Fatalf("events = %v", got)
	}
	if events[1].JobID != jobID || events[1].Printer != serial {
		t.Fatalf("event = %+v", events[1])
	}
	if len(s.store.Get().Jobs) != 0 || len(s.store.Get().Pending) != 0 {
		t.Fatalf("state = %+v", s.store.Get())
	}
}

func TestFailedOnThePrinter(t *testing.T) {
	s := newSetup(t)
	s.pair(t)
	s.studio.set(start())
	s.sync(t)
	s.settle(t)
	s.studio.set()
	s.drv.set(driver.Printing, "printstudio-7d1c2a6e")
	s.sync(t)
	s.drv.mu.Lock()
	s.drv.status.State, s.drv.status.Error = driver.Failed, "Printerfout 0300800A"
	s.drv.mu.Unlock()
	s.sync(t)
	s.sync(t)
	events := s.studio.events()
	if got := types(events); !slices.Equal(got, []string{"STARTED", "FAILED"}) || events[1].Message != "Printerfout 0300800A" {
		t.Fatalf("events = %+v", events)
	}
}

func TestStartRefused(t *testing.T) {
	s := newSetup(t)
	s.pair(t)
	s.drv.fail = errors.New("de printer weigerde het printwerk")
	s.studio.set(start())
	s.sync(t)
	s.settle(t)
	s.studio.set()
	s.sync(t)
	events := s.studio.events()
	if got := types(events); !slices.Equal(got, []string{"FAILED"}) || !strings.Contains(events[0].Message, "weigerde") {
		t.Fatalf("events = %+v", events)
	}
}

func TestCancel(t *testing.T) {
	s := newSetup(t)
	s.pair(t)
	s.studio.set(start())
	s.sync(t)
	s.settle(t)
	s.drv.set(driver.Printing, "printstudio-7d1c2a6e")
	s.studio.set(printstudio.Command{Type: "CANCEL", JobID: jobID, Printer: serial})
	s.sync(t)
	if s.drv.stopped != 1 {
		t.Fatalf("stopped %d", s.drv.stopped)
	}
	// A piece the agent does not have is answered CANCELLED, without touching the printer.
	s.studio.set(printstudio.Command{Type: "CANCEL", JobID: "other", Printer: serial})
	s.sync(t)
	s.studio.set()
	s.sync(t)
	if s.drv.stopped != 1 {
		t.Fatalf("stopped %d", s.drv.stopped)
	}
	if got := types(s.studio.events()); !slices.Equal(got, []string{"STARTED", "CANCELLED", "CANCELLED"}) {
		t.Fatalf("events = %v", got)
	}
	if len(s.store.Get().Jobs) != 0 {
		t.Fatalf("jobs = %+v", s.store.Get().Jobs)
	}
}

func TestEventsWaitForPrintstudio(t *testing.T) {
	s := newSetup(t)
	s.pair(t)
	s.studio.set(start())
	s.sync(t)
	s.settle(t)
	s.studio.set()
	s.studio.mu.Lock()
	s.studio.revoked = true // answers 401: the agent was removed in Printstudio
	s.studio.mu.Unlock()
	s.sync(t)
	d := s.store.Get()
	if d.Paired() {
		t.Fatal("still paired after Printstudio forgot the agent")
	}
	if st := s.agent.Status(); !strings.Contains(st.LastErr, "ontkoppeld") {
		t.Fatalf("status = %+v", st)
	}
	if len(d.Pending) != 1 {
		t.Fatalf("pending = %+v", d.Pending)
	}
}

func TestStatusHidesAccessCodes(t *testing.T) {
	s := newSetup(t)
	s.sync(t)
	st := s.agent.Status()
	if len(st.Printers) != 1 || st.Printers[0].AccessCode != "" || st.Printers[0].State != driver.Idle {
		t.Fatalf("status = %+v", st)
	}
}

func TestDelivered(t *testing.T) {
	a, b, c := state.Event{JobID: "a"}, state.Event{JobID: "b"}, state.Event{JobID: "c"}
	if got := delivered([]state.Event{a, b, c}, []state.Event{a, b}); !slices.Equal(got, []state.Event{c}) {
		t.Fatalf("got %v", got)
	}
	if got := delivered([]state.Event{c}, []state.Event{a}); !slices.Equal(got, []state.Event{c}) {
		t.Fatalf("got %v", got)
	}
}

func TestFileStaysOnTheServer(t *testing.T) {
	c := printstudio.New("https://printstudio.example", "test")
	if _, _, err := c.File(context.Background(), token, "https://elsewhere.example/steal"); err == nil {
		t.Fatal("sent the token to another host")
	}
}
