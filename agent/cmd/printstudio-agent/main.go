// Command printstudio-agent connects the 3D printers on this network to Printstudio: it pairs once with
// the owner's code, then reports the printers' state and starts the paid pieces Printstudio gives them.
//
// Configuration, by environment:
//
//	PRINTSTUDIO_AGENT_DATA    the folder for its state (default /data, the Home Assistant app's own)
//	PRINTSTUDIO_AGENT_LISTEN  the page's address (default :8099 in Home Assistant, ingress only;
//	                          127.0.0.1:8099 elsewhere)
//	PRINTSTUDIO_AGENT_DEBUG   true for debug logging
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/commercus/home-assistant-apps/agent/internal/agent"
	"github.com/commercus/home-assistant-apps/agent/internal/bambu"
	"github.com/commercus/home-assistant-apps/agent/internal/driver"
	"github.com/commercus/home-assistant-apps/agent/internal/state"
	"github.com/commercus/home-assistant-apps/agent/internal/web"
)

// version is set at build time.
var version = "dev"

func main() {
	level := slog.LevelInfo
	if debug, _ := strconv.ParseBool(os.Getenv("PRINTSTUDIO_AGENT_DEBUG")); debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir := env("PRINTSTUDIO_AGENT_DATA", "/data")
	store, err := state.Open(dir)
	if err != nil {
		return err
	}
	inHomeAssistant := os.Getenv("SUPERVISOR_TOKEN") != ""
	listen := env("PRINTSTUDIO_AGENT_LISTEN", "127.0.0.1:8099")
	if inHomeAssistant {
		listen = env("PRINTSTUDIO_AGENT_LISTEN", ":8099")
	}
	log.Info("Printstudio agent", "version", version, "data", dir, "page", listen, "homeAssistant", inHomeAssistant)

	a := agent.New(store, version, func(p state.Printer) driver.Driver {
		return bambu.Connect(bambu.Config{Host: p.Host, Serial: p.Serial, AccessCode: p.AccessCode, Logger: log})
	}, log)

	discovery := bambu.NewDiscovery()
	if conn, err := net.ListenPacket("udp4", ":"+strconv.Itoa(bambu.DiscoveryPort)); err != nil {
		log.Warn("cannot listen for printers on the network; add them by IP address", "error", err)
	} else {
		go func() {
			if err := discovery.Listen(ctx, conn); err != nil {
				log.Warn("stopped listening for printers", "error", err)
			}
		}()
	}

	page := &web.Server{Agent: a, Store: store, Discovery: discovery, Version: version, IngressOnly: inHomeAssistant, Log: log}
	srv := &http.Server{Addr: listen, Handler: page.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errs := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()

	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()

	select {
	case err := <-errs:
		stop()
		<-done
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	<-done
	return nil
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
