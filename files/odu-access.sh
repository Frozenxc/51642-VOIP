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
