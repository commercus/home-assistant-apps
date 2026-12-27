package bambu

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path"
	"strconv"
	"sync"
	"testing"
	"time"

	ftpserver "github.com/fclairamb/ftpserverlib"
	mochi "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
	"github.com/spf13/afero"
)

// fakePrinter is a Bambu printer in LAN mode, as far as the agent sees it: an MQTT broker over TLS that
// answers pushall, project_file and stop on device/<serial>/request with reports on device/<serial>/report,
// and an implicit FTPS server that keeps the uploaded files. Its certificate's common name is the serial,
// as a real printer's is.
type fakePrinter struct {
	t          *testing.T
	serial     string
	accessCode string
	tls        *tls.Config
	broker     *mochi.Server
	running    bool
	ftp        *ftpserver.FtpServer
	files      afero.Fs
	mqttPort   int
	ftpPort    int
	// refuseRoot makes the FTPS server refuse files at its root, as some models do.
	refuseRoot bool
	// noDrive makes it refuse every file, as a printer without a USB drive does.
	noDrive bool

	mu       sync.Mutex
	state    string
	task     string
	commands []map[string]any
	// ack is the result project_file is answered with; empty sends no answer.
	ack string
	// reason goes with it.
	reason string
	// fun is the printer's flags; nil sends none, as a P1 does.
	fun any
}

func newFakePrinter(t *testing.T, serial, accessCode string) *fakePrinter {
	t.Helper()
	f := &fakePrinter{
		t: t, serial: serial, accessCode: accessCode, tls: certificate(t, serial),
		files: afero.NewMemMapFs(), state: "IDLE", ack: "success",
	}
	f.mqttPort = freePort(t)
	f.startBroker()
	t.Cleanup(f.stopBroker)
	f.ftpPort = freePort(t)
	f.startFTP()
	return f
}

func (f *fakePrinter) config() Config {
	return Config{Host: "127.0.0.1", Serial: f.serial, AccessCode: f.accessCode, MQTTPort: f.mqttPort, FTPPort: f.ftpPort}
}

func (f *fakePrinter) startBroker() {
	f.broker = mochi.New(&mochi.Options{InlineClient: true, Logger: slog.New(slog.DiscardHandler)})
	f.running = true
	ledger := &auth.Ledger{
		Auth: auth.AuthRules{{Username: "bblp", Password: auth.RString(f.accessCode), Allow: true}},
		ACL:  auth.ACLRules{{Filters: auth.Filters{"#": auth.ReadWrite}}},
	}
	if err := f.broker.AddHook(new(auth.Hook), &auth.Options{Ledger: ledger}); err != nil {
		f.t.Fatal(err)
	}
	listener := listeners.NewTCP(listeners.Config{
		ID: "printer", Address: "127.0.0.1:" + strconv.Itoa(f.mqttPort), TLSConfig: f.tls,
	})
	if err := f.broker.AddListener(listener); err != nil {
		f.t.Fatal(err)
	}
	if err := f.broker.Subscribe("device/"+f.serial+"/request", 1, f.onRequest); err != nil {
		f.t.Fatal(err)
	}
	go func() { _ = f.broker.Serve() }()
}

// stopBroker takes the printer off the network; startBroker puts it back on the same port.
func (f *fakePrinter) stopBroker() {
	if f.running {
		f.running = false
		_ = f.broker.Close()
	}
}

func (f *fakePrinter) onRequest(_ *mochi.Client, _ packets.Subscription, pk packets.Packet) {
	var msg map[string]map[string]any
	if err := json.Unmarshal(pk.Payload, &msg); err != nil {
		f.t.Errorf("unreadable request: %v", err)
		return
	}
	if push, ok := msg["pushing"]; ok && push["command"] == "pushall" {
		f.report(f.full())
		return
	}
	cmd, ok := msg["print"]
	if !ok {
		return
	}
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	ack := f.ack
	f.mu.Unlock()
	switch cmd["command"] {
	case "project_file":
		if ack != "" {
			f.report(map[string]any{"command": "project_file", "sequence_id": cmd["sequence_id"], "result": ack, "reason": f.reason})
		}
		if ack == "success" {
			f.set("PREPARE", cmd["subtask_name"].(string))
		}
	case "stop":
		f.report(map[string]any{"command": "stop", "sequence_id": cmd["sequence_id"], "result": "success"})
		f.set("FAILED", "")
	}
}

// set changes the printer's state, and reports only what changed, as a P1 does.
func (f *fakePrinter) set(state, task string) {
	f.mu.Lock()
	f.state = state
	if task != "" {
		f.task = task
	}
	change := map[string]any{"command": "push_status", "gcode_state": f.state, "subtask_name": f.task, "mc_percent": 12, "mc_remaining_time": 34}
	f.mu.Unlock()
	f.report(change)
}

func (f *fakePrinter) full() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	full := map[string]any{
		"command": "push_status", "gcode_state": f.state, "subtask_name": f.task,
		"mc_percent": 0, "mc_remaining_time": 0, "print_error": 0,
		"ams": map[string]any{"ams": []any{
			map[string]any{"id": "0", "tray": []any{
				map[string]any{"id": "0", "tray_type": "PLA", "tray_color": "FFFFFFFF", "remain": 80},
				map[string]any{"id": "1", "tray_type": "PETG", "tray_color": "FF5A1FFF", "remain": -1},
				map[string]any{"id": "2"},
				map[string]any{"id": "3", "tray_type": "PLA", "tray_color": "000000FF", "remain": 5},
			}},
		}},
		"vt_tray": map[string]any{"id": "254", "tray_type": "", "tray_color": "00000000"},
	}
	if f.fun != nil {
		full["fun"] = f.fun
	}
	return full
}

func (f *fakePrinter) report(print map[string]any) {
	raw, _ := json.Marshal(map[string]any{"print": print})
	if err := f.broker.Publish("device/"+f.serial+"/report", raw, false, 0); err != nil {
		f.t.Errorf("cannot report: %v", err)
	}
}

func (f *fakePrinter) sent() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.commands...)
}

func (f *fakePrinter) file(name string) []byte {
	raw, err := afero.ReadFile(f.files, name)
	if err != nil {
		return nil
	}
	return raw
}

func (f *fakePrinter) startFTP() {
	f.ftp = ftpserver.NewFtpServer(&ftpDriver{printer: f})
	if err := f.ftp.Listen(); err != nil {
		f.t.Fatal(err)
	}
	go func() { _ = f.ftp.Serve() }()
	f.t.Cleanup(func() { _ = f.ftp.Stop() })
}

type ftpDriver struct{ printer *fakePrinter }

func (d *ftpDriver) GetSettings() (*ftpserver.Settings, error) {
	return &ftpserver.Settings{
		ListenAddr:  "127.0.0.1:" + strconv.Itoa(d.printer.ftpPort),
		TLSRequired: ftpserver.ImplicitEncryption,
	}, nil
}
func (d *ftpDriver) ClientConnected(ftpserver.ClientContext) (string, error) { return "Bambu", nil }
func (d *ftpDriver) ClientDisconnected(ftpserver.ClientContext)              {}
func (d *ftpDriver) GetTLSConfig() (*tls.Config, error)                      { return d.printer.tls, nil }
func (d *ftpDriver) AuthUser(_ ftpserver.ClientContext, user, pass string) (ftpserver.ClientDriver, error) {
	if user != "bblp" || pass != d.printer.accessCode {
		return nil, errors.New("login incorrect")
	}
	return &storage{Fs: d.printer.files, refuseRoot: d.printer.refuseRoot, noDrive: d.printer.noDrive}, nil
}

// storage refuses a file at the root when the printer does.
type storage struct {
	afero.Fs
	refuseRoot bool
	noDrive    bool
}

func (s *storage) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if s.noDrive && flag&os.O_WRONLY != 0 {
		return nil, ftpserver.ErrFileNameNotAllowed
	}
	if s.refuseRoot && flag&os.O_WRONLY != 0 && path.Dir(name) == "/" {
		return nil, os.ErrPermission
	}
	return s.Fs.OpenFile(name, flag, perm)
}

func certificate(t *testing.T, serial string) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: serial},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
