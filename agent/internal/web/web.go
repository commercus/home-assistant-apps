// Package web is the agent's own page: pairing with Printstudio, adding printers, and their state. In Home
// Assistant it is opened through ingress, which logs the user in; elsewhere it listens on localhost only,
// unless told otherwise.
package web

import (
	"context"
	"embed"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/commercus/home-assistant-apps/agent/internal/agent"
	"github.com/commercus/home-assistant-apps/agent/internal/bambu"
	"github.com/commercus/home-assistant-apps/agent/internal/state"
)

//go:embed page.html
var files embed.FS

var page = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"since": func(t time.Time) string {
		if t.IsZero() {
			return "nog niet"
		}
		return time.Since(t).Round(time.Second).String() + " geleden"
	},
	"stateText": func(s string) string { return stateText[s] },
	"developerMode": func(on *bool) string {
		switch {
		case on == nil:
			return "onbekend"
		case *on:
			return "aan"
		default:
			return "uit"
		}
	},
}).ParseFS(files, "page.html"))

var stateText = map[string]string{
	"IDLE": "Klaar", "PREPARING": "Voorbereiden", "PRINTING": "Print", "PAUSED": "Gepauzeerd",
	"FINISHED": "Klaar met printen", "FAILED": "Mislukt", "OFFLINE": "Niet bereikbaar",
}

// Server is the page.
type Server struct {
	Agent     *agent.Agent
	Store     *state.Store
	Discovery *bambu.Discovery
	Version   string
	// IngressOnly accepts requests from Home Assistant's ingress proxy only.
	IngressOnly bool
	Log         *slog.Logger
}

// ingressProxy is the address Home Assistant's ingress proxy calls apps from.
const ingressProxy = "172.30.32.2"

// Handler serves the page and its forms.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /printers", s.printers)
	mux.HandleFunc("POST /pair", s.pair)
	mux.HandleFunc("POST /unpair", s.unpair)
	mux.HandleFunc("POST /printers", s.addPrinter)
	mux.HandleFunc("POST /printers/remove", s.removePrinter)
	return s.guard(mux)
}

// guard refuses requests that do not come through ingress (when it is required), and forms posted from
// another site.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.IngressOnly {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if host != ingressProxy {
				http.Error(w, "Open de agent in Home Assistant.", http.StatusForbidden)
				return
			}
		}
		if r.Method == http.MethodPost {
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || u.Host != r.Host {
					http.Error(w, "Formulier van een andere site.", http.StatusForbidden)
					return
				}
			}
		}
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
		next.ServeHTTP(w, r)
	})
}

type view struct {
	Status  agent.Status
	Found   []bambu.Found
	Version string
	Flash   string
	Error   string
	// Add prefills the add-printer form, from a printer that announced itself.
	Add state.Printer
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, v view) {
	v.Status = s.Agent.Status()
	v.Version = s.Version
	known := map[string]bool{}
	for _, p := range v.Status.Printers {
		known[p.Serial] = true
	}
	if s.Discovery != nil {
		for _, f := range s.Discovery.Found() {
			if !known[f.Serial] {
				v.Found = append(v.Found, f)
			}
		}
		slices.SortFunc(v.Found, func(a, b bambu.Found) int { return strings.Compare(a.Name, b.Name) })
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := page.ExecuteTemplate(w, name, v); err != nil {
		s.Log.Error("cannot show the page", "error", err)
	}
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.render(w, r, "page.html", view{
		Flash: q.Get("ok"),
		Error: q.Get("error"),
		Add:   state.Printer{Serial: q.Get("serial"), Host: q.Get("host"), Model: q.Get("model"), Name: q.Get("name")},
	})
}

func (s *Server) printers(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "printers", view{})
}

// back returns to the page with a message. The address is relative to the form's, so it stays under Home
// Assistant's ingress path, which the agent never sees; http.Redirect would make it absolute.
func back(w http.ResponseWriter, r *http.Request, key, message string) {
	up := "./"
	if depth := strings.Count(strings.Trim(r.URL.Path, "/"), "/"); depth > 0 {
		up = strings.Repeat("../", depth)
	}
	w.Header().Set("Location", up+"?"+url.Values{key: {message}}.Encode())
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Server) pair(w http.ResponseWriter, r *http.Request) {
	server := strings.TrimRight(strings.TrimSpace(r.PostFormValue("server")), "/")
	code := strings.TrimSpace(r.PostFormValue("code"))
	if u, err := url.Parse(server); err != nil || u.Scheme != "https" || u.Host == "" {
		back(w, r, "error", "Het adres van Printstudio moet met https:// beginnen.")
		return
	}
	if code == "" {
		back(w, r, "error", "Vul de koppelcode in die Printstudio toont.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.Agent.Pair(ctx, server, code); err != nil {
		back(w, r, "error", "Koppelen lukte niet: "+err.Error())
		return
	}
	back(w, r, "ok", "Gekoppeld met Printstudio.")
}

func (s *Server) unpair(w http.ResponseWriter, r *http.Request) {
	if err := s.Agent.Unpair(); err != nil {
		back(w, r, "error", err.Error())
		return
	}
	back(w, r, "ok", "Ontkoppeld. Verwijder de agent ook in Printstudio, onder Printers.")
}

func (s *Server) addPrinter(w http.ResponseWriter, r *http.Request) {
	p := state.Printer{
		Serial:     strings.ToUpper(strings.TrimSpace(r.PostFormValue("serial"))),
		Host:       strings.TrimSpace(r.PostFormValue("host")),
		AccessCode: strings.TrimSpace(r.PostFormValue("accessCode")),
		Name:       strings.TrimSpace(r.PostFormValue("name")),
		Model:      strings.TrimSpace(r.PostFormValue("model")),
	}
	if p.Serial == "" || p.Host == "" || p.AccessCode == "" {
		back(w, r, "error", "Vul het serienummer, het IP-adres en de toegangscode in.")
		return
	}
	if p.Name == "" {
		p.Name = p.Serial
	}
	err := s.Store.Update(func(d *state.Data) {
		d.Printers = slices.DeleteFunc(d.Printers, func(o state.Printer) bool { return o.Serial == p.Serial })
		d.Printers = append(d.Printers, p)
	})
	if err != nil {
		back(w, r, "error", err.Error())
		return
	}
	s.Agent.Wake()
	back(w, r, "ok", "Printer "+p.Name+" toegevoegd. Zet hem in Printstudio aan en kies zijn profiel.")
}

func (s *Server) removePrinter(w http.ResponseWriter, r *http.Request) {
	serial := r.PostFormValue("serial")
	err := s.Store.Update(func(d *state.Data) {
		d.Printers = slices.DeleteFunc(d.Printers, func(o state.Printer) bool { return o.Serial == serial })
		delete(d.Jobs, serial)
	})
	if err != nil {
		back(w, r, "error", err.Error())
		return
	}
	s.Agent.Wake()
	back(w, r, "ok", "Printer verwijderd.")
}
