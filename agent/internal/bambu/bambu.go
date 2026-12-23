// Package bambu drives a Bambu Lab printer on the local network, the way Bambu Studio does in LAN mode:
// MQTT over TLS on port 8883 for its state and commands, implicit FTPS on port 990 for the file. Both log
// in as `bblp` with the printer's LAN access code. Current firmware takes commands from other software
// only with LAN-only mode and Developer Mode on.
package bambu

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/textproto"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/jlaffaye/ftp"

	"github.com/commercus/home-assistant-apps/agent/internal/driver"
)

// Config says how to reach a printer. The ports are Bambu's unless a test sets others.
type Config struct {
	Host       string
	Serial     string
	AccessCode string
	MQTTPort   int
	FTPPort    int
	Logger     *slog.Logger
}

// ackTimeout is how long the printer may take to answer a command before it is taken as sent.
const ackTimeout = 20 * time.Second

// pushallEvery asks for the full state now and then: some models send only changes, and may miss one.
const pushallEvery = 5 * time.Minute

// Printer is a connected Bambu printer.
type Printer struct {
	cfg    Config
	log    *slog.Logger
	client mqtt.Client
	seq    atomic.Int64
	stop   chan struct{}

	mu        sync.Mutex
	connected bool
	last      report
	acks      map[string]chan report
}

var _ driver.Driver = (*Printer)(nil)

// Connect starts connecting to the printer and keeps reconnecting; until it is reached it is Offline.
func Connect(cfg Config) *Printer {
	if cfg.MQTTPort == 0 {
		cfg.MQTTPort = 8883
	}
	if cfg.FTPPort == 0 {
		cfg.FTPPort = 990
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	p := &Printer{
		cfg:  cfg,
		log:  cfg.Logger.With("printer", cfg.Serial),
		stop: make(chan struct{}),
		acks: map[string]chan report{},
	}
	opts := mqtt.NewClientOptions().
		AddBroker("tls://" + net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.MQTTPort))).
		SetClientID("printstudio-agent-" + randomID()).
		SetUsername("bblp").
		SetPassword(cfg.AccessCode).
		SetTLSConfig(p.tlsConfig()).
		SetConnectTimeout(10 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(15 * time.Second).
		SetMaxReconnectInterval(time.Minute).
		SetCleanSession(true).
		SetOnConnectHandler(p.onConnect).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			p.log.Warn("lost the printer", "error", err)
			p.setConnected(false)
		})
	p.client = mqtt.NewClient(opts)
	p.client.Connect()
	go p.refresh()
	return p
}

// tlsConfig trusts the printer's own certificate, which Bambu signs with its own CA for the serial: it
// checks the serial instead of a chain. ServerName lets the FTPS data connection resume the control
// connection's TLS session, which the printers require.
func (p *Printer) tlsConfig() *tls.Config {
	serial := p.cfg.Serial
	return &tls.Config{
		ServerName:         serial,
		InsecureSkipVerify: true, //nolint:gosec // checked against the serial in VerifyConnection
		MinVersion:         tls.VersionTLS12,
		ClientSessionCache: tls.NewLRUClientSessionCache(8),
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return nil // a resumed session: checked when it was made
			}
			if cn := cs.PeerCertificates[0].Subject.CommonName; cn != serial {
				return fmt.Errorf("this printer's certificate is for %q, not for serial %q", cn, serial)
			}
			return nil
		},
	}
}

func (p *Printer) onConnect(c mqtt.Client) {
	p.log.Info("connected to the printer")
	topic := "device/" + p.cfg.Serial + "/report"
	if t := c.Subscribe(topic, 0, p.onReport); t.WaitTimeout(10*time.Second) && t.Error() != nil {
		p.log.Error("cannot follow the printer", "error", t.Error())
		return
	}
	p.setConnected(true)
	p.pushall()
}

func (p *Printer) setConnected(connected bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connected = connected
}

func (p *Printer) refresh() {
	tick := time.NewTicker(pushallEvery)
	defer tick.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-tick.C:
			if p.client.IsConnectionOpen() {
				p.pushall()
			}
		}
	}
}

func (p *Printer) pushall() {
	p.publish(map[string]any{"pushing": map[string]any{"sequence_id": p.nextSeq(), "command": "pushall"}}, 0)
}

func (p *Printer) onReport(_ mqtt.Client, msg mqtt.Message) {
	r, ok, err := parse(msg.Payload())
	if err != nil {
		p.log.Debug("unreadable report", "error", err)
		return
	}
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Command != "" && r.Command != "push_status" {
		if ack, waiting := p.acks[r.SequenceID]; waiting {
			delete(p.acks, r.SequenceID)
			ack <- r
		}
		return
	}
	p.last.merge(r)
}

// Status implements driver.Driver.
func (p *Printer) Status() driver.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.connected {
		return driver.Status{State: driver.Offline}
	}
	return p.last.status()
}

func (p *Printer) twoNozzles() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last.twoNozzles()
}

// Start implements driver.Driver: the file goes to the printer's storage over FTPS, then the printer is
// told to print it.
func (p *Printer) Start(ctx context.Context, job driver.Print) error {
	if !p.client.IsConnectionOpen() {
		return errors.New("de printer is niet bereikbaar")
	}
	url, sum, err := p.upload(ctx, job)
	if err != nil {
		return err
	}
	task := strings.TrimSuffix(strings.TrimSuffix(job.Name, ".3mf"), ".gcode")
	mapping, mapping2 := mappings(job.AmsMapping, p.twoNozzles())
	seq := p.nextSeq()
	cmd := map[string]any{"print": map[string]any{
		"sequence_id":    seq,
		"command":        "project_file",
		"param":          fmt.Sprintf("Metadata/plate_%d.gcode", max(job.Plate, 1)),
		"url":            url,
		"file":           job.Name,
		"md5":            sum,
		"project_id":     "0",
		"profile_id":     "0",
		"task_id":        "0",
		"subtask_id":     "0",
		"subtask_name":   task,
		"timelapse":      false,
		"bed_type":       "auto",
		"bed_levelling":  true,
		"bed_leveling":   true,
		"flow_cali":      true,
		"vibration_cali": true,
		"layer_inspect":  false,
		"use_ams":        job.UseAms,
		"ams_mapping":    mapping,
		"ams_mapping2":   mapping2,
	}}
	answer, err := p.command(ctx, seq, cmd)
	if err != nil {
		return err
	}
	if answer != nil && strings.Contains(strings.ToLower(answer.Reason), "verify failed") {
		return errors.New("de printer weigert opdrachten van andere software dan Bambu Studio. Zet op de " +
			"printer LAN-only en Developer Mode aan (Instellingen › Netwerk)")
	}
	if answer != nil && !strings.EqualFold(answer.Result, "success") && answer.Result != "" {
		return fmt.Errorf("de printer weigerde het printwerk: %s %s", answer.Result, answer.Reason)
	}
	return nil
}

// Stop implements driver.Driver.
func (p *Printer) Stop(ctx context.Context) error {
	if !p.client.IsConnectionOpen() {
		return errors.New("de printer is niet bereikbaar")
	}
	seq := p.nextSeq()
	_, err := p.command(ctx, seq, map[string]any{"print": map[string]any{
		"sequence_id": seq, "command": "stop", "param": "",
	}})
	return err
}

// Close implements driver.Driver.
func (p *Printer) Close() {
	close(p.stop)
	p.client.Disconnect(250)
}

// command sends a command and waits a while for the printer's answer; nil when none came, which some
// firmware does not send.
func (p *Printer) command(ctx context.Context, seq string, cmd any) (*report, error) {
	ack := make(chan report, 1)
	p.mu.Lock()
	p.acks[seq] = ack
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.acks, seq)
		p.mu.Unlock()
	}()
	if err := p.publish(cmd, 1); err != nil {
		return nil, err
	}
	timer := time.NewTimer(ackTimeout)
	defer timer.Stop()
	select {
	case r := <-ack:
		return &r, nil
	case <-timer.C:
		p.log.Info("no answer from the printer; taking the command as sent", "sequence", seq)
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *Printer) publish(msg any, qos byte) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	t := p.client.Publish("device/"+p.cfg.Serial+"/request", qos, false, raw)
	if !t.WaitTimeout(10 * time.Second) {
		return errors.New("de printer nam het commando niet aan")
	}
	return t.Error()
}

// upload puts the file on the printer: at the FTP root, which the H2 and X2 series and the A1 take, or in
// cache/ for the models that refuse the root. It returns the URL to print it from and its MD5.
func (p *Printer) upload(ctx context.Context, job driver.Print) (url, sum string, err error) {
	conn, err := ftp.Dial(
		net.JoinHostPort(p.cfg.Host, strconv.Itoa(p.cfg.FTPPort)),
		ftp.DialWithContext(ctx),
		ftp.DialWithTimeout(30*time.Second),
		ftp.DialWithTLS(p.tlsConfig()),
		ftp.DialWithDisabledEPSV(true),
	)
	if err != nil {
		return "", "", fmt.Errorf("de printer neemt geen bestand aan (FTPS): %w", err)
	}
	defer func() { _ = conn.Quit() }()
	if err := conn.Login("bblp", p.cfg.AccessCode); err != nil {
		return "", "", fmt.Errorf("de printer weigert de toegangscode (FTPS): %w", err)
	}
	// The file is read once, so it is kept in memory for a second attempt: sliced files are a few MB.
	raw, err := io.ReadAll(job.File)
	if err != nil {
		return "", "", fmt.Errorf("het printbestand lezen: %w", err)
	}
	digest := md5.Sum(raw) //nolint:gosec // the printer's own check, not security
	sum = strings.ToUpper(hex.EncodeToString(digest[:]))
	name := path.Base(job.Name)
	rootErr := conn.Stor(name, bytes.NewReader(raw))
	if rootErr == nil {
		return "ftp:///" + name, sum, nil
	}
	p.log.Info("the printer refused the file at its root, trying cache/", "error", rootErr)
	// A drive the printer has not used yet has no cache/; the answer for one that is there does not matter.
	_ = conn.MakeDir("cache")
	if err := conn.Stor("cache/"+name, bytes.NewReader(raw)); err != nil {
		if notStored(rootErr) && notStored(err) {
			p.log.Warn("the printer has nowhere to store the file", "root", rootErr, "cache", err)
			return "", "", errNoStorage
		}
		return "", "", fmt.Errorf("het bestand naar de printer sturen: %w", errors.Join(rootErr, err))
	}
	return "file:///sdcard/cache/" + name, sum, nil
}

// errNoStorage: the printer's FTPS server gives only its external storage. The H2, X2 and P2S series keep
// Bambu Studio's prints in their internal memory, which it does not show, so without a USB drive every
// file is refused.
var errNoStorage = errors.New("de printer kan het bestand niet opslaan. Steek een USB-stick in de printer " +
	"(een microSD-kaart bij de A1, P1 en X1). Zit die er al in, controleer dan of hij vol is en zet de " +
	"printer uit en aan")

// notStored tells whether the printer answered that it could not create the file (FTP 553).
func notStored(err error) bool {
	var answer *textproto.Error
	return errors.As(err, &answer) && answer.Code == ftp.StatusBadFileName
}

// mappings is a print's slots (by filament, -1 for one it does not use) as the printer wants them:
// ams_mapping, and next to it, for the H2 and X2 series, ams_mapping2: the AMS unit and its tray, 255 and 255
// for an unused filament. On a printer with two nozzles ([two]) an external spool is a unit of its own (254 or
// 255), and -1 in ams_mapping, as Bambu Studio sends it.
func mappings(slots []int, two bool) ([]int, []map[string]int) {
	first := make([]int, 0, len(slots))
	second := make([]map[string]int, 0, len(slots))
	for _, s := range slots {
		unit, tray := s/4, s%4
		switch {
		case s < 0:
			unit, tray = 255, 255
		case s >= ExternalSlot && two:
			unit, tray = s, 0
			s = -1
		case s >= ExternalSlot:
			unit, tray = secondExternalSlot, 0
		case s >= 128:
			unit, tray = s, 0
		}
		first = append(first, s)
		second = append(second, map[string]int{"ams_id": unit, "slot_id": tray})
	}
	return first, second
}

func (p *Printer) nextSeq() string { return strconv.FormatInt(p.seq.Add(1), 10) }

func randomID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
