package bambu

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"time"
)

// Found is a printer that announced itself on the network.
type Found struct {
	Serial string    `json:"serial"`
	Host   string    `json:"host"`
	Model  string    `json:"model"`
	Name   string    `json:"name"`
	Seen   time.Time `json:"seen"`
}

// DiscoveryPort is where Bambu printers announce themselves, every few seconds, by UDP broadcast in SSDP's
// form (a NOTIFY with Location, USN and Bambu's own DevModel and DevName headers).
const DiscoveryPort = 2021

// Discovery keeps the printers that announced themselves lately.
type Discovery struct {
	mu    sync.Mutex
	found map[string]Found
}

// NewDiscovery starts empty.
func NewDiscovery() *Discovery { return &Discovery{found: map[string]Found{}} }

// Listen takes in announcements on conn until ctx ends.
func (d *Discovery) Listen(ctx context.Context, conn net.PacketConn) error {
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()
	buf := make([]byte, 4096)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if f, ok := ParseAnnouncement(buf[:n], from); ok {
			f.Seen = time.Now()
			d.mu.Lock()
			d.found[f.Serial] = f
			d.mu.Unlock()
		}
	}
}

// Found lists the printers seen in the last ten minutes.
func (d *Discovery) Found() []Found {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []Found
	for serial, f := range d.found {
		if time.Since(f.Seen) > 10*time.Minute {
			delete(d.found, serial)
			continue
		}
		out = append(out, f)
	}
	return out
}

// ParseAnnouncement reads one announcement; ok is false for anything else.
func ParseAnnouncement(packet []byte, from net.Addr) (Found, bool) {
	r := textproto.NewReader(bufio.NewReader(strings.NewReader(string(packet))))
	first, err := r.ReadLine()
	if err != nil || !strings.HasPrefix(first, "NOTIFY") {
		return Found{}, false
	}
	h, err := r.ReadMIMEHeader()
	if err != nil && len(h) == 0 {
		return Found{}, false
	}
	model := h.Get("DevModel.bambu.com")
	serial := h.Get("USN")
	if model == "" || serial == "" {
		return Found{}, false
	}
	host := h.Get("Location")
	if host == "" {
		if udp, ok := from.(*net.UDPAddr); ok {
			host = udp.IP.String()
		}
	}
	return Found{Serial: serial, Host: host, Model: model, Name: h.Get("DevName.bambu.com")}, true
}
