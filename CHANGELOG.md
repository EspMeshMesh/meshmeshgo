# Changelog

## v1.6.0

- ESPHome OTA UDP data phase over multipath (needs espmeshmesh >= 1.8.0 on the coordinator and an esphome-meshmesh build with UDP OTA). The TCP handshake stays on connectpath; the firmware data goes as UDP datagrams to mesh port `0xA7`.
- New config `OtaUdpMode` (`--ota_udp_mode`): `force` (default) makes espota2 choose UDP by holding the first device reply 800 ms, `auto` lets espota2 decide, `off` keeps TCP only.
- New config `OtaUdpGuardMs` (`--ota_udp_guard_ms`): serial guard after each OTA UDP datagram, default 5 ms (ESP32 coordinator) / 20 ms (ESP8266).
- Decode `CMD_MULTIPATH_RECV` (0x77).
- Serial writer wakes up as soon as a frame is queued; unsolicited frames that arrive while a reply is pending are delivered to their handlers instead of being dropped.
