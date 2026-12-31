# JODU51642 OpenWrt VoWiFi → SIP Gateway

[![Platform](https://img.shields.io/badge/ODU-JODU51642%20(ARMv7)-0ea5e9)](#architecture--workflow)
[![Router](https://img.shields.io/badge/IDU-OpenWrt%20ARM64-10b981)](#quick-install)
[![Go](https://img.shields.io/badge/Go-1.24%2B-00ADD8)](#building-from-source)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

Turn a **Jio AirFiber JODU51642** outdoor unit (`192.168.3.1`) and an **ARM64 OpenWrt** router (`192.168.5.1`) into a permanent, standalone **Jio VoWiFi-to-SIP** gateway. Every phone or softphone on your home LAN can place and receive Jio HD voice calls (with DTMF & CNAP caller names) and send/read SMS—with a full **LuCI** management UI built right into OpenWrt.

---

## Features

- **Standalone OpenWrt Service (`procd`)** — Runs directly on the router (`~16 MB` RAM), auto-starts on boot, and activates PDP context 2 (`"ims"`) automatically.
- **Zero-Exposure ODU Access** — Uses a dedicated Dropbear ed25519 key locked down by `/data/jio-bridge-ssh/odu-access.sh` on the ODU's writable `/data` partition (`AT+CSIM`, `AT+CIMI`, `AT+CGSN`, `AT+CGDCONT`, `AT+CGACT` only).
- **Multi-Device Parallel Forking** — Register multiple phones/apps (such as `baresip-studio`) with the same `phone` account; incoming calls ring all devices simultaneously and incoming SMS is delivered to all devices.
- **RFC 4733 DTMF & CNAP Caller ID** — Tested on carrier IVR menus (e.g. `198`) with constant-timestamp RTP telephone-event forwarding and clean CNAP display names.
- **Full LuCI Web UI (`Services → Jio VoWiFi`)**:
  - Live ePDG tunnel, IMS registration, MSISDN, IMSI, IMEI, SMSC, RAM/DB usage, and connected LAN SIP devices
  - **SMS Inbox & Sender** (read old & new SMS from `/etc/jodu/gateway.db` and send SMS directly from LuCI)
  - **Recent Calls** history from `/etc/jodu/gateway.db`
  - **All Config & Settings** (LAN SIP IP/port, ODU IP/port/user/password, custom SIP password, key regeneration, boot enable/disable)

---

## Architecture & Workflow

### System Architecture

```mermaid
flowchart LR
    subgraph ODU["JODU51642 ODU (192.168.3.1)"]
        SIM["Jio USIM"]
        ATCLI["/usr/bin/atcli"]
        HELPER["/data/jio-bridge-ssh/odu-access.sh"]
        SIM <--> ATCLI <--> HELPER
    end

    subgraph IDU["OpenWrt Router (192.168.5.1)"]
        START["/etc/jodu/start (procd)"]
        GW["jodu-gateway (Go + AMR-NB)"]
        DB[("/etc/jodu/gateway.db (SQLite)")]
        API["Loopback API (127.0.0.1:18088)"]
        RPCD["/usr/libexec/rpcd/jodu"]
        LUCI["LuCI Web UI (Services -> Jio VoWiFi)"]

        START --> GW
        GW <--> DB
        GW <--> API
        API <--> RPCD <--> LUCI
    end

    subgraph CARRIER["Jio Core Network"]
        EPDG["Jio ePDG (IKEv2 / IPsec)"]
        IMS["Jio IMS Core (SIP / RTP / SMS)"]
        EPDG <--> IMS
    end

    subgraph LAN["Home LAN (192.168.5.0/24)"]
        PHONE1["Android (baresip-studio)"]
        PHONE2["Desktop / Other SIP Clients"]
    end

    GW <-- "Restricted SSH (USIM AKA + AT)" --> HELPER
    GW <-- "IKEv2 + VirtualNIC" --> EPDG
    GW <-- "SIP UDP :5060 + RTP (Opus/PCMU <-> AMR-WB/AMR-NB)" --> PHONE1
    GW <-- "SIP UDP :5060 + RTP (Opus/PCMU <-> AMR-WB/AMR-NB)" --> PHONE2
```

### Startup, Auth & Call/SMS Flow

```mermaid
sequenceDiagram
    autonumber
    participant Boot as OpenWrt procd (/etc/jodu/start)
    participant ODU as JODU51642 ODU (/usr/bin/atcli)
    participant GW as jodu-gateway
    participant Jio as Jio ePDG & IMS
    participant SIP as LAN SIP Apps / LuCI

    Boot->>ODU: SSH (odu.key): ensure PDP2 "ims" & AT+CGACT=1,2
    Boot->>GW: exec /etc/jodu/gateway -mode serve
    GW->>SIP: Listen UDP 192.168.5.1:5060 & HTTP 127.0.0.1:18088
    GW->>Jio: Resolve ePDG & start IKEv2 EAP-AKA
    Jio-->>GW: AKA Challenge (RAND, AUTN)
    GW->>ODU: AT+CSIM (USIM Authenticate)
    ODU-->>GW: RES, CK, IK
    GW->>Jio: Complete IKEv2 -> Tunnel CONNECTED
    GW->>Jio: IMS SIP REGISTER (IPsec / Sec-Agree)
    Jio-->>GW: 200 OK (IMS registered, MSISDN)
    SIP->>GW: Outbound/Inbound Call (Opus 16k / PCMU + RFC 4733 DTMF)
    GW->>Jio: Transcode AMR-WB 16k / AMR-NB + forward RTP/DTMF
    SIP->>GW: Send/Read SMS (SIP MESSAGE or LuCI /sms)
    GW->>Jio: RP-DATA MO/MT SMS (saved in gateway.db)
```

---

## Repository Structure

```text
.
├── bin/
│   ├── gateway-arm64              # Prebuilt static ARM64 binary (with libopencore-amrnb)
│   ├── gateway-arm64.sha256       # Expected SHA-256 checksum
│   └── OpenCORE-AMR-LICENSE.txt
├── files/
│   ├── jodu.init                  # procd init script (/etc/init.d/jodu)
│   └── odu-access.sh              # Restricted AT command wrapper for /data/jio-bridge-ssh/
├── luci/
│   ├── usr/libexec/rpcd/jodu      # LuCI ubus/rpcd backend (status, sms, calls, setup)
│   ├── usr/share/luci/menu.d/luci-app-jodu.json
│   ├── usr/share/rpcd/acl.d/luci-app-jodu.json
│   └── www/luci-static/resources/view/jodu.js
├── src/                           # Full Go source code (cmd/jodu-gateway + internal/*)
├── install.sh                     # Self-contained OpenWrt installer
├── LICENSE                        # MIT License
└── README.md
```

---

## Quick Install

### Option A (Recommended): Install directly inside OpenWrt IDU SSH (`wget`)

SSH into your OpenWrt IDU (`ssh root@192.168.5.1`) and run:

```sh
wget -O /tmp/51642-voip.tar.gz https://github.com/frozenxc/51642-VOIP/archive/refs/heads/main.tar.gz && \
  tar -xzf /tmp/51642-voip.tar.gz -C /tmp && \
  sh /tmp/51642-VOIP-main/install.sh && \
  rm -rf /tmp/51642-voip.tar.gz /tmp/51642-VOIP-main
```

*(Non-interactive example inside IDU SSH:)*

```sh
wget -O /tmp/51642-voip.tar.gz https://github.com/frozenxc/51642-VOIP/archive/refs/heads/main.tar.gz && \
  tar -xzf /tmp/51642-voip.tar.gz -C /tmp && \
  SIP_IP=192.168.5.1 SIP_PORT=5060 ODU_IP=192.168.3.1 ODU_USER=root ODU_PORT=22 ODU_PASS=your_odu_pass sh /tmp/51642-VOIP-main/install.sh && \
  rm -rf /tmp/51642-voip.tar.gz /tmp/51642-VOIP-main
```

### Option B: Stream from your PC over SSH (offline/local repo)

If your router has no internet access yet, run this from the cloned repo directory on your PC:

```sh
tar --exclude='.git' --exclude='src' -czf - . | \
  ssh root@192.168.5.1 'mkdir -p /tmp/jodu-openwrt && tar -xzf - -C /tmp/jodu-openwrt && sh /tmp/jodu-openwrt/install.sh && rm -rf /tmp/jodu-openwrt'
```

**Installer Prompts & Defaults:**
- **OpenWrt LAN IP:** `192.168.5.1` (auto-detected via UCI)
- **OpenWrt SIP port:** `5060`
- **JODU51642 ODU IP:** `192.168.3.1`
- **JODU51642 SSH user:** `root`
- **JODU51642 SSH port:** `22`
- **JODU51642 SSH password:** your ODU root password

---

## LuCI Web Interface

After installation, open **`http://192.168.5.1`** → **Services → Jio VoWiFi**:

- **Live Status & Line Details:** Service & boot state, ePDG tunnel, IMS registration, MSISDN, IMSI, IMEI, SMSC, RAM/DB size, SIP password reveal, and connected SIP clients.
- **SMS:** Send SMS directly from the browser and read all saved incoming/outgoing messages.
- **Recent Calls:** View call history logged in `/etc/jodu/gateway.db`.
- **Configuration:** Update LAN SIP IP/port, ODU IP/SSH settings, or set a custom SIP password.

---

## SIP Client Setup (`baresip-studio` / Android / Desktop)

- **SIP URI / AoR:** `sip:phone@192.168.5.1`
- **Auth Username:** `phone`
- **Auth Password:** View in LuCI (**Services → Jio VoWiFi**) or run `cat /etc/jodu/sip-password` on the router
- **Outbound Proxy / Transport:** `sip:192.168.5.1:5060;transport=udp`
- **Audio Codec:** `Opus` (16 kHz HD Voice) or `PCMU` (G.711 u-law)
- **DTMF Mode:** `RFC 4733` / `RFC 2833` (RTP)

---

## Building from Source

Requires Go 1.24+, an ARM64 C cross-compiler (`aarch64-linux-gnu-gcc` or Zig/Clang), and a static `libopencore-amrnb.a` for `aarch64`:

```sh
cd src
go test -tags jodu -mod=readonly ./cmd/jodu-gateway ./internal/sipserver ./internal/ims/media
CGO_ENABLED=1 GOOS=linux GOARCH=arm64 \
  go build -tags jodu -mod=readonly -ldflags='-s -w -linkmode external -extldflags -static' \
  -o ../bin/gateway-arm64 ./cmd/jodu-gateway
```

---

## Useful Commands on OpenWrt

```sh
/etc/init.d/jodu status            # Check service status
logread | grep 'start\['           # View gateway & IMS registration logs
ubus call jodu status              # Query JSON status (includes MSISDN, devices)
ubus call jodu messages '{"limit":20}'  # List saved SMS
```

---

## Uninstall / Remove

Run inside OpenWrt IDU SSH (`ssh root@192.168.5.1`) to stop the service and remove all gateway and LuCI files:

```sh
/etc/init.d/jodu stop 2>/dev/null || true
/etc/init.d/jodu disable 2>/dev/null || true
rm -rf /etc/jodu /etc/init.d/jodu \
  /usr/libexec/rpcd/jodu \
  /usr/share/luci/menu.d/luci-app-jodu.json \
  /usr/share/rpcd/acl.d/luci-app-jodu.json \
  /www/luci-static/resources/view/jodu.js \
  /tmp/luci-indexcache /tmp/luci-modulecache
/etc/init.d/rpcd restart
```

*(Optional)* Also remove the restricted SSH helper from the ODU (`192.168.3.1`):

```sh
ssh root@192.168.3.1 'rm -rf /data/jio-bridge-ssh && sed -i "/jio-bridge-ssh/d" /data/ssh/authorized_keys ~/.ssh/authorized_keys 2>/dev/null || true'
```
