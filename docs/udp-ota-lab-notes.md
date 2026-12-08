# UDP OTA lab notes: meshmeshgo 1.6.0

Branch `feat/ota-udp-multipath`. Companion notes:
espmeshmesh `docs/udp-ota-lab-notes.md` and esphome-meshmesh `docs/udp-ota-lab-notes.md`
(both on branch `feat/ota-udp-multipath`).

## What meshmeshgo adds

- `UdpOtaProxy` on each node's :3232 VIP, moving the ESPHome OTA UDP data phase onto mesh
  multipath (port 0xA7) through the 0x77 frame from espmeshmesh 1.8.0.
- `OtaUdpMode` (`force` default, `auto`, `off`) and `OtaUdpGuardMs` (default 5 ms ESP32,
  20 ms ESP8266 coordinator). In force mode the first device reply to the client is held
  800 ms so espota2 sees a "lossy" handshake and switches to UDP.
- Serial: per-session guard time, writer woken when work is queued, unsolicited frames
  delivered while a reply is pending.

## Lab matrix (MP20, 2026-12-08)

Setup: coordinator B575B8 on ttyUSB0 at 115200 baud; nodes node1 C0E5A8, node2 B56EC4,
ESP8266 7560D3 (node3 C16BC8 is not on USB). Starpath topology:
B575B8–C0E5A8, B575B8–B56EC4, C0E5A8–C16BC8, C0E5A8–7560D3.
Client: ESPHome 2026.11.2 `esphome upload`. Images: about 495 KB compressed (ESP32 nodes),
264 KB compressed (ESP8266). During most runs node2 and node1 were reached through the
ESP8266 as repeater ("2 hops"). Times are the ESPHome "Upload took" / "Update took" values.

| # | Target, OtaUdpMode | Path | Result | Upload / total update |
|---|---|---|---|---|
| 1 | node2, off | connectpath TCP, 2 hops | TCP, OK | 58.83 s / 59.01 s |
| 2 | node1, force | direct | UDP, OK | 50.81 s / 51.66 s |
| 3 | node2, force (before serial short-write fix) | direct | UDP, OK; serial port closed for 12 s mid-run | 59.97 s / 60.99 s |
| 3b | node2, force (after fix) | multipath, 2 hops | UDP, OK; 1 datagram dropped by queue bound | 49.73 s / 50.84 s |
| 4 | node2, auto | 2 hops | stayed on TCP (clean handshake), OK | 58.90 s / 59.09 s |
| 5 | ESP8266, force | direct | UDP, OK | 34.60 s / 35.34 s |
| 6 | node2, OTA password, force | 2 hops | UDP + Noise, OK (repeat run after rejoin also OK) | 50.86 s; repeat 47.71 s |
| 7a | node2, ESP8266 repeater reset during handshake | 2 hops | ESPHome retried once, then UDP, OK | 50.72 s upload; 150 s wall |
| 7b | node2, repeater reset 15 s into upload | 2 hops | OK; repeater back < 1 s, 1 frame lost | 48.43 s |
| 7c | node2, repeater held in reset 8 s during upload | 2 hops | OK; data stalled 8 s, resumed | 55.87 s |
| 8a | node1 + ESP8266 concurrent (1 s apart) | shared repeater | node1 OK; ESP8266 **failed**: "ESP requests password, but no password given!" | — |
| 8b | same, ESP8266 started 8 s later | shared repeater | both OK | 65.5 s / 72.2 s |
| 8c | same, started together | shared repeater | both OK | 67.8 s / 78.9 s |

Row 6 note: the first password attempt fell back to TCP because of the meshmeshgo
`ShutdownServer` bug (see below), not because of the password; reruns went over UDP.

## Findings relevant to meshmeshgo

### Serial at 115200 baud is the bottleneck

On the same 2-hop route, UDP upload took about 48–51 s against about 59 s for connectpath TCP.
The UDP throughput (about 10 KB/s) is close to what the 115200 baud serial link can carry. Two
concurrent OTAs share that bandwidth.

### Two meshmeshgo bugs found in the lab and fixed on this branch

1. **Short serial write closed the port** (`946c8c3`). A blocking tty write interrupted by a
   signal returned 27 of 1259 bytes. The writer treated it as fatal and closed the serial port,
   which was down for 12 s in the middle of row 3. Fix: `writeAll` retries short writes and
   EINTR. For guarded sessions (GuardMs > 0) it also waits for the UART to drain before the
   guard starts, so the proxy queue bound reflects the real line rate. The 1.5.2 write loop had
   the same "incomplete write closes the port" behaviour.
2. **Servers not recreated after a node rejoins** (`3ff12df`, also present in 1.5.2).
   `SocketServer.ShutDown` removes the server from `m.Servers` synchronously through
   `listenerClosed`, so ranging over the slice in `ShutdownServer` skipped the OTA server. It
   stayed listening without its UDP proxy and, being counted as existing, kept the node's
   servers from being recreated when the node rejoined after an OTA reboot. The next OTA then
   fell back to TCP (first attempt of row 6). Fix: collect the servers to close first. Covered
   by `TestShutdownServerClosesAllServersOfNode`.

### OPEN: row 8a concurrent OTA failure (to be investigated)

Two concurrent OTAs (node1 and the ESP8266) through the shared ESP8266 repeater: in 1 of 3
runs the ESP8266 upload failed with "ESP requests password, but no password given!". The
coordinator passed the ESP8266's connectpath version reply to the host twice, and ESPHome
read the second copy as a password request. This is in the TCP connectpath handshake, not the
UDP proxy. It may be older connectpath behaviour, or related to the 1.8.0 duplicate-filter
change (the filter is keyed on source+handle, seqnos are shared across a node's connections).
Planned to be tested later.

### No rerouting around a dead repeater

While the ESP8266 repeater was held in reset (row 7c), the path to node2 kept going through it
(`transmission error for B56EC4 via 7560D3 ... after 4 try`), although node2 can reach the
coordinator directly. The path comes from the starpath graph. The OTA survived the 8 s outage;
a longer one depends on ESPHome's retry.

### Recvdups decision and registry

Stefano decided to keep the espmeshmesh recvdups window reset (a seqno 32 or more behind
restarts the window). ESPMeshMesh 1.8.0 is not published to the library registry yet, so
esphome-meshmesh's `cg.add_library("ESPMeshMesh", "1.8.0")` will not resolve until it is.
