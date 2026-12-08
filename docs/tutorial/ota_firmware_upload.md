# OTA prcoedure 

Esphome OTA procedure is supported by the network. 

To upload a new firmware you have to find first the local address of the node. It can be found on the meshmeshgo HUB in the *esphome servers* page.

![Find node for OTA](media/finddiscnode.png)

Next is possible to upload the OTA in the usual esphome way using the local address-

```bash
esphome run ../esphome-configs/shelly1plus.yaml  --device 127.34.201.48 --ota-framework meshmesh
```


## UDP data phase (ESPHome >= 2026.11)

With espmeshmesh >= 1.8.0 on the coordinator and an esphome-meshmesh build that supports it, meshmeshgo >= 1.6.0 carries the ESPHome OTA *data phase* as UDP datagrams over the multipath protocol (mesh port `0xA7`), while the short TCP handshake stays on the connectpath tunnel. Use `esphome run ... --device 127.x.y.z` as usual.

`OtaUdpMode` in `meshmeshgo.json` (or `--ota_udp_mode`):

- `force` (default): meshmeshgo delays the device's first handshake reply by 800 ms so espota2 picks the UDP data phase.
- `auto`: espota2 decides by itself (it picks UDP only on a slow or lossy handshake).
- `off`: no UDP listener, the whole upload uses TCP over connectpath.

`OtaUdpGuardMs` (or `--ota_udp_guard_ms`) sets the serial pause after each datagram (default 5 ms for an ESP32 coordinator, 20 ms for an ESP8266).
