# Rako protocol notes

Protocol facts used by this bridge: from Rako's own documents, python-rako,
and observations on a real installation (an RTC-BRIDGE, firmware
`2.4.4 RTC`, no Hub). Installation-specific details are left out.

## Sources

- "Accessing the Rako Bridge" Rev 2.2.2: https://rakocontrols.com/media/1956/accessing-the-rako-bridge-v222.pdf
- "Accessing the Rako Hub" Rev 0.3.2: https://rakocontrols.com/media/2065/accessing-the-rako-hub.pdf
- "Ignores Guide" (house / group / direct commands): https://cdn.shopify.com/s/files/1/0591/0013/5580/files/ignores-guide.pdf
- "Advanced Control Panel Features" (Whole House OFF): https://rakocontrols.com/media/3972/advanced-control-panel-features.pdf
- python-rako-2025 0.5.2 (MIT, used by the hacs_rako Home Assistant
  integration) and hacs_rako `docs/BRIDGE_BEHAVIOUR.md`: observations from
  another installation (fw 2.5.0 WTC, wired, 25 rooms).
  https://github.com/SimonLeigh/python-rako, https://github.com/SimonLeigh/hacs_rako

## Protocol summary

| Interface | Device | Use |
|---|---|---|
| UDP 9761 `D`/`DXH` | Bridge + Hub | Discovery. Reply `NAME\r\nMAC\r\n[HUB\r\nAPIVER\r\n]` |
| UDP 9761 `Q` 0x51 0x21 | Bridge | Read scene cache (`C` rec) + per-scene stored levels (`X` 0x04 recs), `X` 0xFF = EOF |
| UDP 9761 `R` | Bridge | Control commands (reply `AOK`/`AERROR`) |
| UDP 9761 broadcast `S` | Bridge (fw 1.2.2+) | Status messages, same frame as `R`, CRC excludes length byte |
| TCP 9761 | Bridge | RS232-protocol telnet. Shared with Rasoft - avoid |
| HTTP `/rako.xml` | Bridge | Rooms, channels, names, per-scene levels (hex, 16 bytes) |
| HTTP `/scenes.htm` | Bridge | Scene cache, 2 bytes/room hex |
| HTTP `/rako.cgi?room=&ch=&sc=/lev=/com=` | Bridge | Control (fallback, `-via http` in rakoprobe) |
| TCP 9762 BASIC/JSON | Hub only (fw 3.0.6+) | SUB, STATUS, QUERY, SEND, live tracker/feedback |

A Bridge has no way to read a live dimmer level: scene cache + per-scene
levels give an approximation. A Hub has live levels (`QUERY LEVEL`, tracker
events).

Scene cache 2-byte entry: scene = `(b0 >> 2) & 0x0f`, room = `((b0 & 3) << 8) | b1`.

`S` checksum = (256 - sum(bytes 2..n-1)) & 0xff, excluding `S` and the
length byte.

## Discovery and firewalls

- The bridge replies to a broadcast `DXH` within ~12 ms, unicast to the
  source port of the request.
- A stateful host firewall (e.g. NixOS `nixos-fw`) drops that reply: the
  conntrack entry is for the broadcast address, so the reply is not
  ESTABLISHED. The same firewall drops `S` status broadcasts.
- Fix: allow inbound UDP 9761 and send the discovery broadcast from local
  port 9761 (the reply goes to the source port). The sender also receives its
  own `DXH` broadcast; ignore it.
- In a container this needs host networking (see README).
- `S` broadcasts are sent from the bridge's port 2861 to
  255.255.255.255:9761 and reach Wi-Fi hosts.

## Status frames seen

| Action | Frames seen | Model effect |
|---|---|---|
| Scene button (keypad/app) | `SC1`-`SC4` (0x03-0x06), `OFF` (0x00), ch 0 | scene = cmd - 2; levels from stored levels |
| Bridge automation (timeclock or sensor) | `0x31 SET_SCENE` flags 0, periodic `STOP` | bridge-only, no app |
| Fade buttons | `FADE_UP`/`FADE_DOWN` then 1-8 repeated `STOP` | level unknown afterwards |
| App slider / colour wheel | `0x0C LEVEL_SET` per channel, data = `level level` | exact channel level; scene becomes custom |

- `0x31 SET_SCENE` and `0x34 SET_LEVEL` were not seen from user actions; the
  legacy `SCn`/`0x0C` forms are what the bridge broadcasts. Decode both.
- `SET_SCENE` also appears with 4 data bytes.
- The colour wheel sends no colour: it sets W, R, G, B one channel at a time,
  ~1 s apart, so a colour change takes 4-5 s to settle. Values appear
  pre-scaled by brightness.
- A phone running the Rako app (randomised MAC) broadcasts a copy of every
  `S` frame from its port 9761 while the app is open, and sends `D`
  discovery broadcasts when the app starts.
- Loss: in an hour's capture a few percent of frames were missing from one
  source or the other. Taking frames from any source and merging duplicates
  (same payload within ~2 s) recovers some loss. A missed `LEVEL_SET` or fade
  cannot be recovered on a Bridge; a missed scene can be resynced from the
  scene cache.
- The bridge also broadcasts from port 2860 with its name, MAC and "DHCP/Power
  event occurred" after a restart or DHCP renew.

## Control

Over UDP `R`, each command is answered `AOK\r\n` and echoed as an `S`
broadcast with the same command and data (not converted to the legacy
`SCn`/`0x0C` forms). Verified on the RTC-BRIDGE:

| Command | Frame |
|---|---|
| room 9 IDENT | `52 05 0009 00 08 ea` |
| room 9 scene 1 | `52 07 0009 00 31 01 01 bd` |
| room 9 ch 5 level 50% | `52 07 0009 05 34 01 80 36` |

- `0x34 SET_LEVEL` with 2 data bytes (`flags level`) is accepted; the HTTP
  fallback and legacy `0x0C` are not needed. Flags 0x01 = default rate.
- The scene cache is not updated by a level change at first, but direct
  level changes eventually clear the room's entry (exact trigger unknown).
  Resyncing a room from the scene cache after a `LEVEL_SET`/`SET_LEVEL` would
  wrongly restore the scene's stored levels; only resync rooms whose last
  known change was a scene.
- The echo arrives before `AOK` in our receive order.
- Colour: one `SET_LEVEL` per channel in W, R, G, B order. No colour
  calibration has been done; R 60% / G 12% / B 30% / W 0 looked pink.

## Room 0 (house commands) and groups

Room 0 frames have the same layout as any other room: room 0 ch 0, e.g.
`53 07 0000 00 31 00 01 ce` (SET_SCENE flags 0 scene 1). A wall remote
configured for room 0 sends scenes 1-4 and off there, not only the long-press
Whole House OFF.

What Rako documents:

- Bridge doc parameter table: "Room 0 = Whole House", "Channel 0 = All
  Channels". Nothing more on behaviour.
- Ignores Guide: every product in the same house number responds to room 0
  ("House Commands") by default. In Rasoft a room or a single channel can be
  set to ignore house commands, separately for each of the 16 scenes, off and
  fades. The setting lives in the dimmer modules.
- Group commands (same guide): a room number that is a multiple of 4 is the
  master of the next three (room 8 -> 9, 10, 11). Members ignore their master
  by default; it can be enabled per scene/off/fade.
- Advanced Control Panel Features: a keypad can be set so holding OFF for 4 s
  sends room 0 off, while a short press sends a local room off.
- `rako.xml` contains no ignore or group settings, and neither bridge
  document mentions a way to read them. The Rasoft project file holds them.

Consequence: which rooms and channels follow a room-0 (or group master) frame
cannot be known from the bridge, and a room that follows sends no frame of
its own. A house scene does not seem to create per-room scene cache entries.
Applying room 0 to every room is only the Rako default. Not implemented;
options:

- (a) apply to every room, plus a per-installation exclusion setting;
- (b) mark every room uncertain and resync from the scene cache (only useful
  if a house command updates per-room cache entries, which looks unlikely);
- (c) learn by observation - not possible, followers send nothing.

python-rako-2025 does not handle room 0 either: it skips room 0 in the scene
cache and stores room-0 frames as a separate room 0.

## Undocumented 0x33 (from python-rako-2025)

Another installation saw instruction 0x33 from keypad buttons mapped to
another room: `53 08 009e 00 33 80 ff 01 af` (lights on) then
`... 80 ff 00 ..` (off). Working reading `data = [flags, level, on/off]`.
Our decoder ignores 0x33.

## Other differences from python-rako-2025 (not implemented)

- Command check: they treat the `S` echo (144-306 ms) as confirmation, retry
  once after 1.5 s of silence; `AOK` (677-770 ms) only means the bridge
  parsed the request. They saw commands lost with no echo; we wait for `AOK`
  only.
- Pacing: one command in flight, min interval 1.25 s (they now doubt that
  figure; another implementer reports 150 ms reliable on wireless), commands
  for the same target coalesced (a slider drag sends its final value), STOP
  sent immediately. We serialise sends and wait for `AOK` (~0.7 s each), no
  coalescing.
- The bridge itself repeats some keypad events ~200 ms apart from the same
  source; they dedupe on (room, ch, cmd, data) within 300 ms. Our dedup only
  merges copies from a different source. Harmless for levels/scenes.
- Flags bit 3 (0x08) marks occupancy-sensor frames there (flags 9 vs 1).
- They accept frames with a bad CRC (logged); we drop them.

## Checking a new installation

Run a passive capture (`rakoprobe -listen`) and note the time of every press
and what physically changed:

1. Read `scenes.htm` before and after each press: does a house command change
   any per-room entry?
2. Each keypad or remote: scene buttons (1-4), off, up/down, and a 4 s hold
   on off. For each: the frame sent and which channels changed.
3. The Rako app "Whole House" target: compare its frames with the keypads'.
4. Look for 0x33 and group master frames (room numbers that are multiples
   of 4).
5. Ask the installer for the Rasoft project file: it holds the ignore and
   group settings and answers most of this directly.

## Tooling

`cmd/rakoprobe` - read-only probe by default. Prints decoded
room/channel/scene state (current level = stored level of the cached scene,
or unknown). During `-listen` it decodes `S` frames, merges duplicates from
other senders, and prints the updated room state after each change. `-raw`
dumps HTTP bodies and UDP hex.

Control (UDP scene, level and ident verified on an RTC-BRIDGE; `-via http`
and `-rgbw` as a single command untested). Needs `-host` and `-room`; exactly
one of `-scene N`, `-off`, `-level 0-255|N%`, `-ident`, `-rgbw R,G,B,W`.
`-ch` defaults to 0 (whole room). `-rgbw` takes four levels (0-255 or N%)
and sends one `SET_LEVEL` per channel in W, R, G, B order (the app's order),
waiting for each `AOK`. Channels are found by name (Red/Green/Blue/White) or
given with `-rgbwch R,G,B,W`; `-ch` is rejected with `-rgbw`. Checked
against the bridge config unless `-force`; room 0 (whole house) needs
`-allrooms`. `-dryrun` prints the frame only. `-via http` uses `rako.cgi`
instead of UDP `R`. Watches for `AOK` and the `S` echo for `-after` (3 s),
then prints the scene cache entry and tracked room state. Exits non-zero
without a success reply.

    rakoprobe -host <bridge-ip> -room 9 -scene 1
    rakoprobe -host <bridge-ip> -room 9 -ch 5 -level 50%
    rakoprobe -host <bridge-ip> -room 13 -ident -dryrun
    rakoprobe -host <bridge-ip> -room 9 -rgbw 60%,12%,30%,0

Build for a Raspberry Pi:

    GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o build-linux-arm64/rakoprobe ./cmd/rakoprobe
