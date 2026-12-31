#!/bin/sh
# Minimal, single-command OpenWrt installer for JODU51642 VoWiFi -> SIP gateway.
# Runs directly on OpenWrt (BusyBox ash) with no PC or extra packages needed.
set -eu
umask 077

DEFAULT_SHA256="6755afd8724a1ff08b6a16adc5ddda0c4eb5807dde829bdb9afcf4ae472a7841"
GATEWAY_SHA256="${GATEWAY_SHA256:-$DEFAULT_SHA256}"
REPO_RAW_URL="${REPO_RAW_URL:-}"
GATEWAY_URL="${GATEWAY_URL:-${REPO_RAW_URL:+$REPO_RAW_URL/bin/gateway-arm64}}"
FORCE_REGEN="${FORCE_REGEN:-0}"

SCRIPT_DIR=""
if [ -n "${0:-}" ] && [ -f "$0" ]; then
    SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
fi

for cmd in dropbearkey dbclient sha256sum hexdump grep sed awk head; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        printf 'Missing required OpenWrt command: %s\n' "$cmd" >&2
        exit 1
    fi
done

ARCH=$(uname -m)
if [ "$ARCH" != "aarch64" ] && [ -z "${ALLOW_NON_ARM64:-}" ]; then
    printf 'Expected aarch64 OpenWrt router (got %s).\n' "$ARCH" >&2
    exit 1
fi

DEFAULT_SIP_IP=$(uci -q get network.lan.ipaddr 2>/dev/null || true)
DEFAULT_SIP_IP=${DEFAULT_SIP_IP%%/*}
[ -n "$DEFAULT_SIP_IP" ] || DEFAULT_SIP_IP="192.168.5.1"

TTY_IN="/dev/tty"
[ -r "$TTY_IN" ] || TTY_IN="/dev/stdin"

ask() {
    var=$1; text=$2; def=$3
    eval "cur=\${$var:-}"
    [ -z "$cur" ] || return 0
    printf '%s [%s]: ' "$text" "$def" > "$TTY_IN" 2>/dev/null || printf '%s [%s]: ' "$text" "$def"
    IFS= read -r val < "$TTY_IN" || val=""
    eval "$var=\${val:-\$def}"
}

ask SIP_IP   "OpenWrt LAN IP"    "$DEFAULT_SIP_IP"
ask SIP_PORT "OpenWrt SIP port"  "5060"
ask ODU_IP   "JODU51642 ODU IP"  "192.168.3.1"
ask ODU_USER "JODU51642 SSH user" "root"
ask ODU_PORT "JODU51642 SSH port" "22"

if [ "${ODU_READY:-0}" != "1" ] && [ -z "${ODU_PASS+x}" ]; then
    printf 'JODU51642 SSH password (leave empty if key already trusted): ' > "$TTY_IN" 2>/dev/null || true
    if IFS= read -r -s ODU_PASS < "$TTY_IN" 2>/dev/null; then
        printf '\n' > "$TTY_IN" 2>/dev/null || true
    else
        IFS= read -r ODU_PASS < "$TTY_IN" || ODU_PASS=""
    fi
fi

mkdir -p /etc/jodu /root/.ssh
chmod 700 /etc/jodu /root/.ssh

# 1. Generate per-router Dropbear key and SIP password
if [ ! -s /etc/jodu/odu.key ] || [ "$FORCE_REGEN" = "1" ]; then
    printf '==> Generating Dropbear ed25519 key...\n'
    rm -f /etc/jodu/odu.key /etc/jodu/odu.key.pub
    dropbearkey -t ed25519 -f /etc/jodu/odu.key >/dev/null
    dropbearkey -y -f /etc/jodu/odu.key | grep '^ssh-ed25519 ' > /etc/jodu/odu.key.pub
    chmod 600 /etc/jodu/odu.key /etc/jodu/odu.key.pub
fi
if [ ! -s /etc/jodu/odu.key.pub ]; then
    dropbearkey -y -f /etc/jodu/odu.key | grep '^ssh-ed25519 ' > /etc/jodu/odu.key.pub
fi
PUB_KEY=$(cat /etc/jodu/odu.key.pub)

if [ ! -s /etc/jodu/sip-password ] || [ "$FORCE_REGEN" = "1" ]; then
    printf '==> Generating random SIP password...\n'
    head -c 18 /dev/urandom | hexdump -v -e '1/1 "%02x"' > /etc/jodu/sip-password
    printf '\n' >> /etc/jodu/sip-password
    chmod 600 /etc/jodu/sip-password
fi
SIP_PASS=$(cat /etc/jodu/sip-password)

# 2. Prepare ODU SSH helper on /data (JODU51642 rootfs is read-only)
if [ "${ODU_READY:-0}" = "1" ]; then
    printf '==> Using preinstalled restricted ODU key...\n'
else
odu_ssh() {
    y_flag=""
    if [ "${1:-}" = "--pin" ]; then
        y_flag="-y"
        shift
    fi
    p_args=""
    [ "$ODU_PORT" = "22" ] || p_args="-p $ODU_PORT"
    if [ -n "${ODU_PASS:-}" ]; then
        # shellcheck disable=SC2086
        DROPBEAR_PASSWORD="$ODU_PASS" dbclient $y_flag -T $p_args "$ODU_USER@$ODU_IP" "$@"
    else
        # shellcheck disable=SC2086
        dbclient $y_flag -T $p_args "$ODU_USER@$ODU_IP" "$@"
    fi
}

printf '==> Connecting to ODU (%s@%s:%s) and pinning host key...\n' "$ODU_USER" "$ODU_IP" "$ODU_PORT"
if ! odu_ssh --pin 'test -x /usr/bin/atcli'; then
    printf 'ERROR: Cannot reach /usr/bin/atcli on %s@%s:%s.\n' "$ODU_USER" "$ODU_IP" "$ODU_PORT" >&2
    exit 1
fi

printf '==> Verifying SIM AT+CSIM...\n'
CSIM_OUT=$(odu_ssh 'timeout -s KILL 10 flock -x /var/lock/jodu_atc.lock timeout -s KILL 6 /usr/bin/atcli '\''AT+CSIM=14,"00A40004023F00"'\''')
if ! printf '%s\n' "$CSIM_OUT" | grep -q '+CSIM:'; then
    printf 'ERROR: ODU did not answer AT+CSIM:\n%s\n' "$CSIM_OUT" >&2
    exit 1
fi

printf '==> Installing restricted AT helper & router key on ODU (/data)...\n'
odu_ssh 'set -eu; umask 077; mkdir -p /data/jio-bridge-ssh /data/odu; cat > /data/jio-bridge-ssh/odu-access.sh; chmod 700 /data/jio-bridge-ssh/odu-access.sh' <<'EOF'
#!/bin/sh
set -eu
export PATH=/bin:/usr/bin:/sbin:/usr/sbin
raw=${SSH_ORIGINAL_COMMAND:-}
p1="timeout -s KILL 10 flock -x /var/lock/jodu_atc.lock timeout -s KILL 6 sh -c 'if [ -x /sbin/lux_atc ]; then exec /sbin/lux_atc \"\$1\"; else exec /usr/bin/atcli \"\$1\"; fi' _ '"
p2="timeout -s KILL 16 flock -x /var/lock/jodu_atc.lock timeout -s KILL 10 /usr/bin/atcli '"
case "$raw" in
  "$p1"*"'") at=${raw#"$p1"}; at=${at%\'} ;;
  "$p2"*"'") at=${raw#"$p2"}; at=${at%\'} ;;
  *) exit 125 ;;
esac
case "$at" in
  AT+CIMI|AT+CGSN|AT+CGDCONT\?|'AT+CGDCONT=2,"IPV4V6","ims"'|AT+CGACT\?|AT+CGACT=0,2|AT+CGACT=1,2) ;;
  AT+CSIM=*)
    pair=${at#AT+CSIM=}
    len=${pair%%,*}
    hex=${pair#*,\"}
    hex=${hex%\"}
    [ "$at" = "AT+CSIM=$len,\"$hex\"" ] && [ "$len" = "${#hex}" ] || exit 125
    case "$hex" in *[!A-F0-9]*) exit 125 ;; esac
    echo "$hex" | grep -Eq '^00(A4000402(3F00|2F00|6F07|6FAD|6F42)|A40000023F00|A404(04|0C)[0-9A-F]{2}A0000000871002([0-9A-F]{2}){0,9}|B000000[49]|B2(0[1-9A-C])04[0-9A-F]{2}|C00000[0-9A-F]{2}|8800812210[0-9A-F]{32}10[0-9A-F]{32})$' || exit 125
    ;;
  *) exit 125 ;;
esac
exec timeout -s KILL 10 flock -x /var/lock/jodu_atc.lock timeout -s KILL 6 /usr/bin/atcli "$at"
EOF

AUTH_LINE="command=\"/data/jio-bridge-ssh/odu-access.sh\",no-port-forwarding,no-agent-forwarding,no-X11-forwarding,no-pty $PUB_KEY"
printf '%s\n' "$AUTH_LINE" | odu_ssh 'set -eu; umask 077; touch /data/odu/authorized_keys; line=$(cat); grep -Fqx "$line" /data/odu/authorized_keys || printf "%s\n" "$line" >> /data/odu/authorized_keys; chmod 600 /data/odu/authorized_keys'
unset ODU_PASS
fi

# 3. Install gateway binary (local file or download)
printf '==> Installing /etc/jodu/gateway...\n'
if [ -n "$SCRIPT_DIR" ] && [ -s "$SCRIPT_DIR/bin/gateway-arm64" ]; then
    cp "$SCRIPT_DIR/bin/gateway-arm64" /etc/jodu/gateway.tmp
elif [ -n "${GATEWAY_BIN:-}" ] && [ -s "$GATEWAY_BIN" ]; then
    cp "$GATEWAY_BIN" /etc/jodu/gateway.tmp
elif [ -n "$GATEWAY_URL" ]; then
    if command -v wget >/dev/null 2>&1; then
        wget -qO /etc/jodu/gateway.tmp "$GATEWAY_URL"
    elif command -v uclient-fetch >/dev/null 2>&1; then
        uclient-fetch -qO /etc/jodu/gateway.tmp "$GATEWAY_URL"
    elif command -v curl >/dev/null 2>&1; then
        curl -fsSL -o /etc/jodu/gateway.tmp "$GATEWAY_URL"
    else
        printf 'ERROR: Need wget, uclient-fetch, or curl to download %s\n' "$GATEWAY_URL" >&2
        exit 1
    fi
else
    printf 'ERROR: bin/gateway-arm64 not found locally and GATEWAY_URL is unset.\n' >&2
    exit 1
fi

if [ "$GATEWAY_SHA256" != "skip" ]; then
    printf '%s  /etc/jodu/gateway.tmp\n' "$GATEWAY_SHA256" | sha256sum -c -
fi
chmod 700 /etc/jodu/gateway.tmp
mv /etc/jodu/gateway.tmp /etc/jodu/gateway

# 4. Write startup wrapper (ensures HOME=/root and PDP context 2 "ims" active) and procd init script
cat > /etc/jodu/start <<EOF
#!/bin/sh
set -u
export HOME=/root
at_odu() {
    dbclient -p "$ODU_PORT" -i /etc/jodu/odu.key -T "$ODU_USER@$ODU_IP" "timeout -s KILL 16 flock -x /var/lock/jodu_atc.lock timeout -s KILL 10 /usr/bin/atcli '\$1'" </dev/null 2>/dev/null || true
}
cgd=\$(at_odu 'AT+CGDCONT?')
if ! printf '%s\n' "\$cgd" | grep -qi '"ims"'; then
    at_odu 'AT+CGDCONT=2,"IPV4V6","ims"' >/dev/null
    sleep 1
fi
at_odu 'AT+CGACT=0,2' >/dev/null
sleep 1
at_odu 'AT+CGACT=1,2' >/dev/null
sleep 2
exec /etc/jodu/gateway -mode serve -dropbear-key /etc/jodu/odu.key -sip-ip "$SIP_IP" -sip-port "$SIP_PORT" -odu-host "$ODU_USER@$ODU_IP" -odu-port "$ODU_PORT" < /etc/jodu/sip-password
EOF
chmod 700 /etc/jodu/start

cat > /etc/init.d/jodu <<'EOF'
#!/bin/sh /etc/rc.common
START=98
STOP=10
USE_PROCD=1

start_service() {
    procd_open_instance
    procd_set_param command /etc/jodu/start
    procd_set_param respawn 300 60 0
    procd_set_param term_timeout 20
    procd_set_param stdout 1
    procd_set_param stderr 1
    procd_set_param env HOME=/root GOMEMLIMIT=40MiB GOGC=50
    procd_close_instance
}
EOF
chmod 755 /etc/init.d/jodu

# 5. Optional tiny LuCI web UI (~10 KB, zero RAM overhead when idle)
if [ -d /usr/share/luci/menu.d ] && [ -d /usr/libexec/rpcd ]; then
    printf '==> Installing LuCI status/setup page (Services -> Jio VoWiFi)...\n'
    mkdir -p /usr/share/luci/menu.d /usr/share/rpcd/acl.d /usr/libexec/rpcd /www/luci-static/resources/view
    fetch_file() {
        src_rel=$1 dst=$2 mode=$3
        if [ -n "$SCRIPT_DIR" ] && [ -f "$SCRIPT_DIR/luci/$src_rel" ]; then
            cp "$SCRIPT_DIR/luci/$src_rel" "$dst"
        elif [ -n "${REPO_RAW_URL:-}" ]; then
            if command -v wget >/dev/null 2>&1; then wget -qO "$dst" "$REPO_RAW_URL/luci/$src_rel"
            elif command -v uclient-fetch >/dev/null 2>&1; then uclient-fetch -qO "$dst" "$REPO_RAW_URL/luci/$src_rel"
            elif command -v curl >/dev/null 2>&1; then curl -fsSL -o "$dst" "$REPO_RAW_URL/luci/$src_rel"
            else return 1; fi
        else
            return 1
        fi
        chmod "$mode" "$dst"
    }
    fetch_file "usr/share/luci/menu.d/luci-app-jodu.json" /usr/share/luci/menu.d/luci-app-jodu.json 644 || true
    fetch_file "usr/share/rpcd/acl.d/luci-app-jodu.json" /usr/share/rpcd/acl.d/luci-app-jodu.json 644 || true
    fetch_file "usr/libexec/rpcd/jodu" /usr/libexec/rpcd/jodu 755 || true
    fetch_file "www/luci-static/resources/view/jodu.js" /www/luci-static/resources/view/jodu.js 644 || true
    rm -f /tmp/luci-indexcache* /tmp/luci-modulecache/* 2>/dev/null || true
    /etc/init.d/rpcd restart >/dev/null 2>&1 || true
fi

printf '==> Enabling and starting /etc/init.d/jodu...\n'
/etc/init.d/jodu enable
/etc/init.d/jodu restart

printf '\nSetup complete!\n'
printf '  SIP Server : %s:%s (UDP)\n' "$SIP_IP" "$SIP_PORT"
printf '  Username   : phone\n'
printf '  Auth ID    : phone\n'
printf '  Password   : %s\n' "$SIP_PASS"
printf '  Codec      : PCMU (G.711 u-law)\n'
printf '  Check logs : logread | grep start\n'
