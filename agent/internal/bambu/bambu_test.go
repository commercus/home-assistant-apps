package bambu

import (
	"bytes"
	"context"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/commercus/home-assistant-apps/agent/internal/driver"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestStatusAndTrays(t *testing.T) {
	fake := newFakePrinter(t, "01P00A000000001", "12345678")
	p := Connect(fake.config())
	defer p.Close()

	eventually(t, "the printer's state", func() bool { return p.Status().State == driver.Idle })
	trays := p.Status().Trays
	want := []driver.Tray{
		{Slot: 0, Type: "PLA", Colour: "#FFFFFF", Remaining: ptr(80), Nozzle: ptr(0)},
		{Slot: 1, Type: "PETG", Colour: "#FF5A1F", Nozzle: ptr(0)},
		{Slot: 3, Type: "PLA", Colour: "#000000", Remaining: ptr(5), Nozzle: ptr(0)},
	}
	if !reflect.DeepEqual(trays, want) {
		t.Fatalf("trays = %+v, want %+v", trays, want)
	}
}

func TestStartUploadsAndPrints(t *testing.T) {
	fake := newFakePrinter(t, "01P00A000000002", "12345678")
	p := Connect(fake.config())
	defer p.Close()
	eventually(t, "the printer", func() bool { return p.Status().State == driver.Idle })

	content := []byte("sliced file")
	err := p.Start(context.Background(), driver.Print{
		Name: "printstudio-abcd1234.gcode.3mf", File: bytes.NewReader(content), Size: int64(len(content)),
		Plate: 2, AmsMapping: []int{-1, 3}, UseAms: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := fake.file("/printstudio-abcd1234.gcode.3mf"); !bytes.Equal(got, content) {
		t.Fatalf("uploaded %q", got)
	}
	cmd := fake.sent()[0]
	checks := map[string]any{
		"command": "project_file", "param": "Metadata/plate_2.gcode", "url": "ftp:///printstudio-abcd1234.gcode.3mf",
		"subtask_name": "printstudio-abcd1234", "use_ams": true, "md5": "",
	}
	for k, v := range checks {
		if k == "md5" {
			if s, _ := cmd[k].(string); len(s) != 32 || strings.ToUpper(s) != s {
				t.Errorf("md5 = %v", cmd[k])
			}
			continue
		}
		if cmd[k] != v {
			t.Errorf("%s = %v, want %v", k, cmd[k], v)
		}
	}
	if !reflect.DeepEqual(cmd["ams_mapping"], []any{-1.0, 3.0}) {
		t.Errorf("ams_mapping = %v", cmd["ams_mapping"])
	}
	wantMapping2 := []any{
		map[string]any{"ams_id": 255.0, "slot_id": 255.0},
		map[string]any{"ams_id": 0.0, "slot_id": 3.0},
	}
	if !reflect.DeepEqual(cmd["ams_mapping2"], wantMapping2) {
		t.Errorf("ams_mapping2 = %v", cmd["ams_mapping2"])
	}
	eventually(t, "the print to start", func() bool {
		s := p.Status()
		return s.State == driver.Preparing && s.Task == "printstudio-abcd1234" && s.Progress != nil
	})

	if err := p.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the print to stop", func() bool { return p.Status().State == driver.Failed })
}

func TestStartFallsBackToCache(t *testing.T) {
	fake := newFakePrinter(t, "01P00A000000003", "12345678")
	fake.refuseRoot = true
	p := Connect(fake.config())
	defer p.Close()
	eventually(t, "the printer", func() bool { return p.Status().State == driver.Idle })

	err := p.Start(context.Background(), driver.Print{Name: "a.gcode.3mf", File: strings.NewReader("x"), Plate: 1})
	if err != nil {
		t.Fatal(err)
	}
	if fake.file("/cache/a.gcode.3mf") == nil {
		t.Fatal("not in cache/")
	}
	if url := fake.sent()[0]["url"]; url != "file:///sdcard/cache/a.gcode.3mf" {
		t.Fatalf("url = %v", url)
	}
}

func TestStartWithoutADrive(t *testing.T) {
	fake := newFakePrinter(t, "20P90A000000005", "12345678")
	fake.noDrive = true
	p := Connect(fake.config())
	defer p.Close()
	eventually(t, "the printer", func() bool { return p.Status().State == driver.Idle })

	err := p.Start(context.Background(), driver.Print{Name: "a.gcode.3mf", File: strings.NewReader("x"), Plate: 1})
	if err == nil || !strings.Contains(err.Error(), "USB-stick") {
		t.Fatalf("err = %v", err)
	}
	if len(fake.sent()) != 0 {
		t.Fatal("told to print a file it does not have")
	}
}

func TestStartWithoutDeveloperMode(t *testing.T) {
	fake := newFakePrinter(t, "20P90A000000006", "12345678")
	fake.ack, fake.reason = "failed", "mqtt message verify failed"
	p := Connect(fake.config())
	defer p.Close()
	eventually(t, "the printer", func() bool { return p.Status().State == driver.Idle })

	err := p.Start(context.Background(), driver.Print{Name: "a.gcode.3mf", File: strings.NewReader("x"), Plate: 1})
	if err == nil || !strings.Contains(err.Error(), "Developer Mode") {
		t.Fatalf("err = %v", err)
	}
}

func TestSaysWhetherDeveloperModeIsOn(t *testing.T) {
	// The H2C's flags with Developer Mode on and off, and ha-bambulab's sample of each.
	for flags, want := range map[string]*bool{
		"14027FF18FFF9CB7": ptr(true), "14027FF1AFFF9CB7": ptr(false),
		"3EC18FFF9CFF": ptr(true), "3EC1AFFF9CFF": ptr(false),
		"": nil, "niets": nil,
	} {
		if got := fun(flags).developerMode(); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v", flags, got)
		}
	}

	printer := newFakePrinter(t, "20P90A000000007", "12345678")
	printer.fun = "3EC1AFFF9CFF"
	p := Connect(printer.config())
	defer p.Close()
	eventually(t, "Developer Mode off", func() bool { on := p.Status().DeveloperMode; return on != nil && !*on })
	printer.set("IDLE", "")
	printer.report(map[string]any{"command": "push_status", "fun": "3EC18FFF9CFF"})
	eventually(t, "Developer Mode on", func() bool { on := p.Status().DeveloperMode; return on != nil && *on })
	// Whatever a printer puts there, the rest of its report counts.
	printer.report(map[string]any{"command": "push_status", "fun": 12, "gcode_state": "RUNNING"})
	eventually(t, "the state", func() bool { return p.Status().State == driver.Printing })
	if on := p.Status().DeveloperMode; on == nil || !*on {
		t.Errorf("Developer Mode = %v after an unreadable value", on)
	}
	printer.stopBroker()
	eventually(t, "offline", func() bool { return p.Status().State == driver.Offline })
	if p.Status().DeveloperMode != nil {
		t.Error("an unreachable printer says nothing")
	}
}

func TestRefusedPrint(t *testing.T) {
	fake := newFakePrinter(t, "01P00A000000004", "12345678")
	fake.ack = "fail"
	p := Connect(fake.config())
	defer p.Close()
	eventually(t, "the printer", func() bool { return p.Status().State == driver.Idle })

	err := p.Start(context.Background(), driver.Print{Name: "a.gcode.3mf", File: strings.NewReader("x"), Plate: 1})
	if err == nil || !strings.Contains(err.Error(), "weigerde") {
		t.Fatalf("err = %v", err)
	}
}

func TestWrongAccessCodeStaysOffline(t *testing.T) {
	fake := newFakePrinter(t, "01P00A000000005", "12345678")
	cfg := fake.config()
	cfg.AccessCode = "wrong"
	p := Connect(cfg)
	defer p.Close()
	time.Sleep(500 * time.Millisecond)
	if s := p.Status().State; s != driver.Offline {
		t.Fatalf("state = %s", s)
	}
	err := p.Start(context.Background(), driver.Print{Name: "a.gcode.3mf", File: strings.NewReader("x")})
	if err == nil {
		t.Fatal("started on a printer it cannot reach")
	}
}

func TestOtherCertificateIsRefused(t *testing.T) {
	fake := newFakePrinter(t, "01P00A000000006", "12345678")
	cfg := fake.config()
	cfg.Serial = "01P00A999999999"
	p := Connect(cfg)
	defer p.Close()
	time.Sleep(500 * time.Millisecond)
	if s := p.Status().State; s != driver.Offline {
		t.Fatalf("connected to a printer with another serial: %s", s)
	}
}

func TestReconnects(t *testing.T) {
	fake := newFakePrinter(t, "01P00A000000007", "12345678")
	p := Connect(fake.config())
	defer p.Close()
	eventually(t, "the printer", func() bool { return p.Status().State == driver.Idle })

	fake.stopBroker()
	eventually(t, "the printer to drop", func() bool { return p.Status().State == driver.Offline })
	fake.startBroker()
	fake.set("RUNNING", "elsewhere")
	eventually(t, "the printer to come back", func() bool { return p.Status().State == driver.Printing })
}

func TestMergesPartialReports(t *testing.T) {
	var r report
	for _, msg := range []string{
		`{"print":{"gcode_state":"RUNNING","mc_percent":10,"subtask_name":"a","ams":{"ams":[{"id":"1","tray":[{"id":"2","tray_type":"PLA","tray_color":"112233FF"}]}]}}}`,
		`{"print":{"mc_percent":11}}`,
		`{"print":{"print_error":50364437}}`,
	} {
		next, ok, err := parse([]byte(msg))
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		r.merge(next)
	}
	s := r.status()
	if s.State != driver.Printing || *s.Progress != 11 || s.Task != "a" || s.Error != "Printerfout 03008015" {
		t.Fatalf("status = %+v", s)
	}
	if len(s.Trays) != 1 || s.Trays[0].Slot != 6 || s.Trays[0].Colour != "#112233" {
		t.Fatalf("trays = %+v", s.Trays)
	}
}

func TestExternalSpools(t *testing.T) {
	next, _, _ := parse([]byte(`{"print":{"vir_slot":[{"id":"254","tray_type":"PETG","tray_color":"FFFFFFFF"},{"id":"255","tray_type":"PLA","tray_color":"000000FF"}]}}`))
	var r report
	r.merge(next)
	trays := r.status().Trays
	if len(trays) != 2 || trays[0].Slot != 254 || trays[1].Slot != 255 {
		t.Fatalf("trays = %+v", trays)
	}
	if *trays[0].Nozzle != 1 || *trays[1].Nozzle != 0 {
		t.Fatalf("nozzles = %d, %d", *trays[0].Nozzle, *trays[1].Nozzle)
	}
	for _, tc := range []struct {
		two    bool
		first  []int
		second []map[string]int
	}{
		{true, []int{-1, -1, 128, 5, -1}, []map[string]int{
			{"ams_id": 254, "slot_id": 0}, {"ams_id": 255, "slot_id": 0}, {"ams_id": 128, "slot_id": 0},
			{"ams_id": 1, "slot_id": 1}, {"ams_id": 255, "slot_id": 255},
		}},
		{false, []int{254, 255, 128, 5, -1}, []map[string]int{
			{"ams_id": 255, "slot_id": 0}, {"ams_id": 255, "slot_id": 0}, {"ams_id": 128, "slot_id": 0},
			{"ams_id": 1, "slot_id": 1}, {"ams_id": 255, "slot_id": 255},
		}},
	} {
		first, second := mappings([]int{254, 255, 128, 5, -1}, tc.two)
		if !reflect.DeepEqual(first, tc.first) || !reflect.DeepEqual(second, tc.second) {
			t.Fatalf("mappings, two nozzles %v = %v, %v", tc.two, first, second)
		}
	}
}

// An X2D as it reports itself: an AMS 2 Pro on the main nozzle (1), one spool on the auxiliary (0).
func TestSpoolsSayWhichNozzleTheyFeed(t *testing.T) {
	next, _, _ := parse([]byte(`{"print":{"ams":{"ams":[
		{"id":"0","info":"10000103","tray":[{"id":"0","tray_type":"PLA","tray_color":"FFFFFFFF"}]},
		{"id":"1","info":"10000E03","tray":[{"id":"0","tray_type":"PLA","tray_color":"00FF00FF"}]},
		{"id":"2","info":"?","tray":[{"id":"0","tray_type":"PLA","tray_color":"0000FFFF"}]}]},
		"vir_slot":[{"id":"254","tray_type":""},{"id":"255","tray_type":"PLA","tray_color":"000000FF"}]}}`))
	var r report
	r.merge(next)
	trays := r.status().Trays
	if len(trays) != 4 {
		t.Fatalf("trays = %+v", trays)
	}
	if *trays[0].Nozzle != 1 || trays[1].Nozzle != nil || trays[2].Nozzle != nil {
		t.Fatalf("AMS nozzles = %v, %v, %v", trays[0].Nozzle, trays[1].Nozzle, trays[2].Nozzle)
	}
	if trays[3].Slot != 255 || *trays[3].Nozzle != 0 {
		t.Fatalf("external = %+v", trays[3])
	}
}

func TestAnnouncement(t *testing.T) {
	packet := "NOTIFY * HTTP/1.1\r\nHOST: 239.255.255.250:1990\r\nServer: Buildroot/2018.02-rc3 UPnP/1.0 ssdpd/1.8\r\n" +
		"Location: 192.168.1.50\r\nNT: urn:bambulab-com:device:3dprinter:1\r\nUSN: 01P00A000000001\r\n" +
		"Cache-Control: max-age=1800\r\nDevModel.bambu.com: C12\r\nDevName.bambu.com: Werkplaats\r\n" +
		"DevConnect.bambu.com: lan\r\nDevBind.bambu.com: free\r\n\r\n"
	f, ok := ParseAnnouncement([]byte(packet), &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1)})
	if !ok || f.Serial != "01P00A000000001" || f.Host != "192.168.1.50" || f.Model != "C12" || f.Name != "Werkplaats" {
		t.Fatalf("found = %+v, %v", f, ok)
	}
	if _, ok := ParseAnnouncement([]byte("M-SEARCH * HTTP/1.1\r\n\r\n"), nil); ok {
		t.Fatal("took a search for an announcement")
	}
}

func ptr[T any](v T) *T { return &v }
