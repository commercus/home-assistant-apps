# Commercus apps for Home Assistant

Apps (formerly add-ons) for Home Assistant, by Commercus.

| App | What it does |
| --- | --- |
| [Printstudio-agent](printstudio-agent) | Prints paid Printstudio orders on the 3D printers on your network |

## Installing

In Home Assistant, open Settings › Apps › App store, choose Repositories in the menu, and add:

```text
https://github.com/commercus/home-assistant-apps
```

## Layout

- `printstudio-agent/`: the Home Assistant app: its `config.yaml` and the documentation Home Assistant
  shows (Dutch, for the shop owner).
- `agent/`: the agent itself, in Go. It talks to Printstudio's agent API and drives the printers;
  Bambu Lab's in `internal/bambu`. Without Home Assistant it runs with Docker as well.
- `.github/workflows/ci.yaml`: tests every change. On `main`, it builds the image for every
  architecture the app lists, pushes it to `ghcr.io/commercus/printstudio-agent:<version>` and signs it
  with cosign. The version is the one in `printstudio-agent/config.yaml`, and an existing version is
  never rebuilt: raise it to release.

## Developing

```bash
cd agent
go vet ./... && go test -race ./...
PRINTSTUDIO_AGENT_DATA=$(mktemp -d) go run ./cmd/printstudio-agent   # its page on http://127.0.0.1:8099
```

The tests run a fake Bambu printer: an MQTT broker over TLS and an implicit FTPS server, in process.
