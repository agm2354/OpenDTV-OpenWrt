# OpenDTV for OpenWrt

This experimental feed contains an IT9175 userspace tuner driver and a TV
streaming server for MyGica/PT275 and GMA Now USB tuners (`048d:275a`). It is
based on the [OpenDTV server fork](https://github.com/agm2354/OpenDTV-Server).
The driver is reused from
[stick-tv-player](https://github.com/TomBPotochek/stick-tv-player), pinned to
commit `0f93e6c5f9acc0bc15535cdd82b0cfcccb7292f3` and licensed MIT.

The server implements a dashboard, channel scanning, M3U streams, an XMLTV
guide, and weekly or monthly scan schedules. Viewers of services on the same
multiplex are intended to share a tuner; different multiplexes require separate
dongles. The server attempts to reconnect interrupted streams when a tuner
returns.

**This is experimental, not a tested release.** Testing with the router and
dongles is still required, including firmware
loading, signal lock, scanning, EPG, reconnects and multi-viewer streaming.
The driver uses libusb in userspace; it is not a Linux kernel DVB driver.

## Install the prebuilt test APKs

Unsigned test packages for OpenWrt 25.12.5 (`aarch64_cortex-a53`) are on the
[Releases page](https://github.com/agm2354/OpenDTV-OpenWrt/releases). They are
untested on hardware. Copy the two APKs from the same release to `/tmp` on the
router, then run (adjust the filenames if using a newer release):

```sh
apk add --allow-untrusted /tmp/opendtv-it9175-2026.11.21-r2.apk /tmp/opendtv-server-0.1.0-r1.apk
/etc/init.d/opendtv-server enable
/etc/init.d/opendtv-server restart
```

## Build for the Telstra AW1000

Use an OpenWrt SDK or build tree matching the exact OpenWrt release and target
installed on the router. The upstream OpenWrt device profile identifies the
AW1000 as `qualcommax/ipq807x` with an IPQ8072 SoC. Do not install an IPK built
for a different release or architecture.

1. Clone this repository and add it as a local OpenWrt feed. Ensure the standard
   OpenWrt packages feed is enabled for Go, and use an OpenWrt tree that
   provides Rust package support.

   ```sh
   echo 'src-link opendtv /path/to/OpenDTV-OpenWrt' >> feeds.conf
   ./scripts/feeds update packages
   ./scripts/feeds update opendtv
   ./scripts/feeds install opendtv-server opendtv-it9175
   ```

2. Select `opendtv-server` and `opendtv-it9175` in `make menuconfig`, and
   build them using the matching AW1000 SDK/build configuration. The Rust
   package fetches locked Cargo dependencies during the build and needs network
   access. Build compatibility has not yet been verified.
3. Install the resulting packages and their dependencies on the router. Connect
   the tuner, then enable and start the service:

   ```sh
   /etc/init.d/opendtv-server enable
   /etc/init.d/opendtv-server start
   ```

4. Open `http://<router-lan-ip>:9981/` and run a channel scan. The dashboard
   links to `/playlist.m3u` and `/epg.xml`. For initial tuner diagnostics, run:

   ```sh
   stick-cli list
   stick-cli status 14
   stick-cli scan --from 14 --to 51
   stick-cli tune 14 --seconds 10 -o /tmp/multiplex.ts
   ```

The first tuner access loads firmware over USB. `status` reports signal lock,
and `tune` captures the full multiplex. The service runs as root for USB access.
Its HTTP interface has **no authentication or encryption**: restrict access to
a trusted LAN and do not expose port 9981 to the internet.

Scans cover UHF channels 14-51, observe each locked frequency for 10 seconds,
and require an idle tuner. Empty or failed scans
keep the existing channel list. Scheduled scans use the router's local time and
only run while the service is running. Broadcast guide data depends on what the
stations transmit and may be incomplete.
