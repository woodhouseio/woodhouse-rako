# woodhouse-rako

Woodhouse bridge for Rako lighting (RA/RTC/WA/WTC-BRIDGE, UDP and HTTP). A
Rako Hub (TCP 9762) is not supported and is ignored when discovered.

Each Rako room becomes one woodhouse device:

- root endpoint: info, online, identify (room IDENT) and a `scene` mode
  (Off, the room's scene names or "Scene N", plus read-only Custom and Unknown)
- one endpoint per light, labelled with the channel name: a dimmer is a `light`
  with brightness, a channel of type `switch` is `on_off`, and channels named
  Red, Green, Blue (and optionally White) are grouped into one `light` with
  brightness and hue/saturation, labelled "Colour"

Device IDs are `rako<bridge MAC><"r"><room number>`, so a bridge that moves to
another IP address keeps its devices.

## Usage

    woodhouse-rako --store <dir> --addr <core host:port> [--id rako] [--host <bridge IP>]... [--read-only] [--debug]

| Flag | Meaning |
|---|---|
| `--store` | config storage directory (required) |
| `--addr` | woodhouse-core address (required unless `WOODHOUSE_CORE_ADDR` is set) |
| `--id` | bridge ID, default `$WOODHOUSE_CLIENT_ID`, else `rako` |
| `--host` | bridge IP address, repeatable; used in addition to discovery |
| `--read-only` | publish state but refuse every control command |
| `--debug` | debug logging, including every status frame |

### Installing from Woodhouse

woodhouse-core can install this bridge as a container from its client store,
and asks for the settings in `woodhouse-client.json` (`config_schema`). Inside
the container the bridge reads its configuration from the environment:

| Variable | Meaning |
|---|---|
| `WOODHOUSE_CORE_ADDR` | core address, e.g. `unix:///run/woodhouse/core.sock`; used when `--addr` is not given |
| `WOODHOUSE_CLIENT_ID` | bridge ID; used when `--id` is not given |
| `WOODHOUSE_PAIR_TOKEN_FILE` | file holding the install token, so the bridge pairs without a manual comparison |
| `WOODHOUSE_CLIENT_CONFIG` | JSON of the settings entered at install: `host` (array of bridge IPv4 addresses), `read_only` (bool) and `debug` (bool) |

A flag set on the command line wins over `WOODHOUSE_CLIENT_CONFIG`, which wins
over the built-in default.

Bridges are also found by a `DXH` broadcast every 5 minutes (best effort).

## Network requirements

The bridge replies to discovery and broadcasts its status frames to UDP port
9761, and replies to commands at the sender's port. The bridge process
therefore binds UDP 9761 itself, and the host firewall must allow inbound UDP
9761 (on woodhouse-os, `networking.firewall.allowedUDPPorts`). Only one process
per host can listen on it: `rakoprobe -listen` and this bridge cannot run at
the same time.

## Behaviour

- State comes from the bridge's `S` status broadcasts. Commands (`R` frames,
  answered with AOK or AERROR) do not change state themselves; the published
  state follows the bridge's echo. A bridge error or timeout is returned to
  the caller.
- The configuration (`rako.xml`, UDP cache query) is re-read every 10 minutes
  and after a STORE frame. Rooms whose channels changed are removed and
  rebuilt; new rooms are added.
- The scene cache is read every 60 seconds and applied only to rooms whose
  last known change was a scene.
- Room devices go offline after 3 consecutive failed polls and come back on the
  first success or any status frame.
- The light `transition` parameter is ignored: the bridge's default fade rate
  is used.

## Known limits

- A bridge cannot report live levels. After a fade (fade buttons) the levels
  are unknown: brightness keeps its last value, and only a fade up sets `on`.
  Levels are derived from the active scene's stored levels and from `S` frames,
  so a lost frame (about 2-4% over wifi) leaves them wrong until the next
  change. A lost scene change is recovered by the 60 second resync; a lost level
  change is not.
- Colour mapping is uncalibrated: brightness is the largest channel, white
  desaturates, and the white channel is only used for saturations below 10%.
  A colour change is sent as one command per channel (W, R, G, B), so it takes
  a moment to settle.
- Untested on real hardware: rooms above 255, several bridges on one LAN,
  STORE handling, scene names in `rako.xml`.
- The woodhouse SDK cannot remove services from or add them to a live device,
  so a room whose channels change is removed and re-added.
- Only one bridge per IP, and the `rako.xml` `hostMAC` is the bridge identity.

## Development

    task test          # go test -race ./...
    task build         # build the bridge for this machine
    task build-tool    # build cmd/rakoprobe, the diagnostic tool
    GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o build-linux-arm64/woodhouse-rako .

Protocol notes are in NOTES.md.

## Container image

Releases (tags `v*`) are published to `ghcr.io/woodhouseio/woodhouse-rako:<version>` (linux/amd64 and linux/arm64, `FROM scratch`, non-root uid 65532). The client manifest (`woodhouse-client.json`) is embedded as the OCI label `io.woodhouse.client`.

- The store directory is `/data` (default `--store /data`); mount a volume there. `--addr` or `WOODHOUSE_CORE_ADDR` must be supplied.
- Host networking is required: discovery is a UDP broadcast and the bridge binds UDP 9761 for status broadcasts (`--network host`). Only one process per host can hold UDP 9761.
- Local build: `task image` builds on the Linux host named by `IMAGE_HOST` in `.env` (rsync, cross-compile, rootless podman via `nix shell`; no push).
