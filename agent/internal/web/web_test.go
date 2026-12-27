package web

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/commercus/home-assistant-apps/agent/internal/agent"
	"github.com/commercus/home-assistant-apps/agent/internal/bambu"
	"github.com/commercus/home-assistant-apps/agent/internal/driver"
	"github.com/commercus/home-assistant-apps/agent/internal/state"
)

type idle struct{ driver.Driver }

func (idle) Status() driver.Status {
	return driver.Status{State: driver.Printing, Trays: []driver.Tray{{Slot: 0, Type: "PLA", Colour: "#FF5A1F"}}}
}
func (idle) Close() {}

func newServer(t *testing.T, ingressOnly bool) (*Server, *state.Store) {
	t.Helper()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	a := agent.New(store, "test", func(state.Printer) driver.Driver { return idle{} }, log)
	return &Server{Agent: a, Store: store, Discovery: bambu.NewDiscovery(), Version: "1.2.3", IngressOnly: ingressOnly, Log: log}, store
}

func do(h http.Handler, method, target, from string, form url.Values, header map[string]string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr = from + ":4000"
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range header {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestIngressOnly(t *testing.T) {
	s, _ := newServer(t, true)
	h := s.Handler()
	if w := do(h, "GET", "/", "192.168.1.20", nil, nil); w.Code != http.StatusForbidden {
		t.Fatalf("a browser on the network got %d", w.Code)
	}
	w := do(h, "GET", "/", ingressProxy, nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Koppelcode") || !strings.Contains(w.Body.String(), "1.2.3") {
		t.Fatalf("ingress got %d: %s", w.Code, w.Body.String())
	}
}

func TestAddPrinterKeepsTheCodeOffThePage(t *testing.T) {
	s, store := newServer(t, false)
	h := s.Handler()
	w := do(h, "POST", "/printers", "127.0.0.1", url.Values{
		"name": {"X2D"}, "host": {"192.168.1.50"}, "serial": {" 01p00a000000001 "}, "accessCode": {"87654321"},
	}, nil)
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "./?") {
		t.Fatalf("got %d %s", w.Code, w.Header().Get("Location"))
	}
	p, ok := store.Get().Printer("01P00A000000001")
	if !ok || p.AccessCode != "87654321" || p.Host != "192.168.1.50" {
		t.Fatalf("printer = %+v", p)
	}
	s.Agent.Sync(t.Context())
	page := do(h, "GET", "/", "127.0.0.1", nil, nil).Body.String()
	if !strings.Contains(page, "X2D") || !strings.Contains(page, "#FF5A1F") || strings.Contains(page, "87654321") {
		t.Fatalf("page: %s", page)
	}
	fragment := do(h, "GET", "/printers", "127.0.0.1", nil, nil).Body.String()
	if !strings.Contains(fragment, "Developer Mode onbekend") || strings.Contains(fragment, "<html") {
		t.Fatalf("fragment: %s", fragment)
	}

	w = do(h, "POST", "/printers/remove", "127.0.0.1", url.Values{"serial": {"01P00A000000001"}}, nil)
	if !strings.HasPrefix(w.Header().Get("Location"), "../?") {
		t.Fatalf("back to %s", w.Header().Get("Location"))
	}
	if len(store.Get().Printers) != 0 {
		t.Fatal("not removed")
	}
}

func TestAddPrinterNeedsItsCode(t *testing.T) {
	s, store := newServer(t, false)
	w := do(s.Handler(), "POST", "/printers", "127.0.0.1", url.Values{"host": {"192.168.1.50"}, "serial": {"X"}}, nil)
	if !strings.Contains(w.Header().Get("Location"), "error=") || len(store.Get().Printers) != 0 {
		t.Fatalf("got %s", w.Header().Get("Location"))
	}
}

func TestFormFromAnotherSite(t *testing.T) {
	s, store := newServer(t, false)
	w := do(s.Handler(), "POST", "/printers", "127.0.0.1", url.Values{
		"host": {"10.0.0.1"}, "serial": {"X"}, "accessCode": {"1"},
	}, map[string]string{"Origin": "https://evil.example"})
	if w.Code != http.StatusForbidden || len(store.Get().Printers) != 0 {
		t.Fatalf("got %d", w.Code)
	}
}

func TestPairNeedsHTTPS(t *testing.T) {
	s, _ := newServer(t, false)
	w := do(s.Handler(), "POST", "/pair", "127.0.0.1", url.Values{"server": {"http://printstudio.example"}, "code": {"ABCD"}}, nil)
	if !strings.Contains(w.Header().Get("Location"), "error=") {
		t.Fatalf("got %s", w.Header().Get("Location"))
	}
}
