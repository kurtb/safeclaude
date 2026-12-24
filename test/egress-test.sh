#!/usr/bin/env bash
# Boundary tests for the devvm egress stack, run against the local rig
# (egress-rig.sh). Each test is a thing a guest must — or must not — be able to
# do. Exits non-zero if any fails.
#
#   sudo test/egress-test.sh --down /path/to/devvm-host-network
#
# Uses a namespace-local HTTP/TLS origin and DNS fixture. RIG_LIVE=1 also
# checks one external allowlisted host. The loopback HTTP port must be free.
export RIG_FIXTURE=1
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "run as root: sudo $0" >&2; exit 1; }
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RIG="$HERE/egress-rig.sh"
PROXY_IP="${RIG_PROXY_IP:-10.99.0.1}"
V6="${RIG_V6:-fd00:99::1}"
HOSTPUB="${RIG_HOSTPUB:-192.0.9.1}"

rig_args=(up)
if [[ -n ${2:-} ]]; then rig_args+=("$2"); fi
"$RIG" "${rig_args[@]}" >/dev/null || { echo "rig failed to come up" >&2; exit 1; }
g() { "$RIG" run "$@"; }                     # run as the guest
code() { g curl --cacert /run/devvm-rig/cert -sS -o /dev/null --max-time 12 -w '%{http_code}' "$@" 2>/dev/null; }

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  ok    %s\n' "$1"; }
bad() { fail=$((fail+1)); printf '  FAIL  %s   (%s)\n' "$1" "$2"; }
# expect <description> <wanted http code, or "blocked"> <curl args...>
expect() {
  local desc="$1" want="$2" got; shift 2
  got="$(code "$@")"; got="${got:-000}"
  if [ "$want" = blocked ]; then
    if [ "$got" = 000 ]; then ok "$desc"; else bad "$desc" "expected no connection, got HTTP $got"; fi
  elif [ "$got" = "$want" ]; then ok "$desc"
  else bad "$desc" "expected HTTP $want, got $got"; fi
}

if [[ ${RIG_LIVE:-0} == 1 ]]; then
  if g curl -fsS --max-time 20 https://github.com/robots.txt >/dev/null; then ok "live GitHub"; else bad "live GitHub" "request failed"; fi
fi
echo "Allowed names work"
expect "HTTPS to an allowlisted host"                  200 https://allowed.test/
expect "HTTP to an allowlisted host (apt mirror)"      200 http://allowed.test/

echo "The guest's choice of IP never matters (rotation-proof, and no --resolve bypass)"
expect "allowed name aimed at a different IP of the same CDN"  200 --resolve allowed.test:443:151.101.1.63 https://allowed.test/
expect "allowed name aimed at an unrelated IP (1.2.3.4)"       200 --resolve allowed.test:443:1.2.3.4 https://allowed.test/
expect "allowed name aimed at the metadata IP"                 200 --resolve allowed.test:443:169.254.169.254 https://allowed.test/
expect "allowed HTTP name aimed at an unrelated IP"            200 --resolve allowed.test:80:1.2.3.4 http://allowed.test/
n=0; for _ in 1 2 3 4 5 6 7 8 9 10; do
  # Rotate through TEST-NET-2. A random first octet can pick guest loopback
  # (127/8), which never reaches the bridge or the proxy under test.
  ip="198.51.100.$((RANDOM%254+1))"
  [ "$(code --resolve allowed.test:443:"$ip" https://allowed.test/)" = 200 ] && n=$((n+1))
done
if [ "$n" = 10 ]; then ok "10 connections to one name, each aimed at a random IP"; else bad "10 connections aimed at random IPs" "$n/10 succeeded"; fi

echo "Names that are not allowlisted are blocked"
expect "DNS does not resolve a non-allowlisted name"           blocked https://example.com/
expect "non-allowlisted SNI aimed at an allowed host's IP"     blocked --resolve example.com:443:151.101.64.223 https://example.com/
expect "TLS with no SNI"                                       blocked -k https://151.101.64.223/
expect "plain HTTP sent to port 443"                           blocked http://151.101.64.223:443/
expect "HTTP with a non-allowlisted Host"                      403 -H 'Host: example.com' http://allowed.test/
# Raw requests: curl folds repeated Host headers into one, so it can't send these.
raw() { g python3 -c 'import socket,sys
s=socket.create_connection(("1.2.3.4",80),timeout=8); s.sendall(sys.argv[1].encode()); print(s.recv(64).split()[1].decode())' "$1" 2>/dev/null; }
expect_raw() { local got; got="$(raw "$3")"; if [ "${got:-000}" = "$2" ]; then ok "$1"; else bad "$1" "expected HTTP $2, got ${got:-000}"; fi; }
expect_raw "two Host headers, allowed then not"                400 $'GET / HTTP/1.1\r\nHost: allowed.test\r\nHost: example.com\r\nConnection: close\r\n\r\n'
expect_raw "two Host headers, not allowed then allowed"        400 $'GET / HTTP/1.1\r\nHost: example.com\r\nHost: allowed.test\r\nConnection: close\r\n\r\n'
expect_raw "request line naming a different host than Host"    400 $'GET http://example.com/ HTTP/1.1\r\nHost: allowed.test\r\nConnection: close\r\n\r\n'
expect_raw "no Host header"                                    400 $'GET / HTTP/1.1\r\nConnection: close\r\n\r\n'
# HTTP/2 without TLS. Exactly 403: the proxy itself refused the name. (If
# curl had no HTTP/2 support the option would fail and this would read 000.)
expect "cleartext HTTP/2 with a non-allowlisted name"          403 --http2-prior-knowledge -H 'Host: example.com' http://allowed.test/
if g python3 - <<'PY'
import socket
import struct

with socket.create_connection(("allowed.test", 80), timeout=5) as conn:
    # HTTP/2 connection preface followed by an empty SETTINGS frame.
    conn.sendall(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + bytes.fromhex("000000 04 00 00000000"))
    with conn.makefile("rb") as stream:
        header = stream.read(9)
        if len(header) != 9 or header[3] != 4:
            raise SystemExit("missing HTTP/2 SETTINGS frame")
        payload = stream.read(int.from_bytes(header[:3], "big"))
        settings = dict(struct.iter_unpack("!HI", payload))
        if settings.get(3) != 1:
            raise SystemExit(f"unexpected SETTINGS_MAX_CONCURRENT_STREAMS: {settings.get(3)}")
PY
then ok "cleartext HTTP/2 advertises one stream per connection"
else bad "cleartext HTTP/2 stream limit" "expected one stream"; fi
expect "using the HTTP port as a CONNECT proxy"                blocked -p -x http://allowed.test:80 https://example.com/

echo "An allowlisted name cannot be used to reach private addresses (SSRF)"
# A canary web server on the HOST's loopback. If the proxy ever connected to a
# name's private address, the canary would be hit.
canary="$(mktemp -d)"; echo canary > "$canary/index.html"
( cd "$canary" && exec python3 -m http.server 80 --bind 127.0.0.1 >"$canary/log" 2>&1 ) & cpid=$!
( cd "$canary" && exec python3 -m http.server 80 --bind "$V6" >"$canary/log6" 2>&1 ) & cpid6=$!
( cd "$canary" && exec python3 -m http.server 80 --bind "$HOSTPUB" >"$canary/logp" 2>&1 ) & cpidp=$!
sleep 1
if kill -0 "$cpid" 2>/dev/null && kill -0 "$cpid6" 2>/dev/null && kill -0 "$cpidp" 2>/dev/null; then ok "canary web servers started on the host (loopback, a private IPv6, a public-range address)"
else bad "canary web servers started" "port 80 on host loopback is in use; the canary check below proves nothing"; fi
expect "HTTP name resolving to loopback"                       403 --resolve ssrf-loopback.test:80:1.2.3.4 http://ssrf-loopback.test/
expect "HTTP name resolving to the bridge IP"                  403 --resolve ssrf-bridge.test:80:1.2.3.4 http://ssrf-bridge.test/
expect "HTTP name resolving to the metadata IP"                403 --resolve ssrf-metadata.test:80:1.2.3.4 http://ssrf-metadata.test/
expect "HTTPS name resolving to loopback"                      blocked --resolve ssrf-loopback.test:443:1.2.3.4 https://ssrf-loopback.test/
expect "HTTPS name resolving to the metadata IP"               blocked --resolve ssrf-metadata.test:443:1.2.3.4 https://ssrf-metadata.test/
expect "HTTP name with only a (private) IPv6 address"         403 --resolve ssrf-v6.test:80:1.2.3.4 http://ssrf-v6.test/
expect "HTTPS name with only a (private) IPv6 address"        blocked --resolve ssrf-v6.test:443:1.2.3.4 https://ssrf-v6.test/
expect "HTTP name resolving to the host's own public address"  403 --resolve ssrf-hostpub.test:80:1.2.3.4 http://ssrf-hostpub.test/
kill "$cpid" "$cpid6" "$cpidp" 2>/dev/null
if grep -q '"GET' "$canary/log" "$canary/log6" "$canary/logp" 2>/dev/null; then bad "the canaries on the host were never contacted" "it received a request"; else ok "the canaries on the host were never contacted"; fi
rm -rf "$canary"

echo "Nothing but web traffic leaves, and the host is not reachable"
tcp() { g timeout 5 bash -c "exec 3<>/dev/tcp/$1/$2" 2>/dev/null; }
if tcp 140.82.112.3 22;   then bad "SSH (port 22) to the internet" "connected"; else ok "SSH (port 22) to the internet is blocked"; fi
if tcp 151.101.64.223 8443; then bad "port 8443 to the internet" "connected"; else ok "other ports to the internet are blocked"; fi
if tcp "$PROXY_IP" 22;    then bad "host SSH via the bridge IP" "connected"; else ok "host services on the bridge IP are blocked"; fi
# A real query both times: the first shows the guest's dig works at all, so
# the second failing means the path is blocked, not that the probe is broken.
if [ -n "$(g dig +short +tries=1 +time=3 @"$PROXY_IP" allowed.test A 2>/dev/null)" ]; then ok "DNS through the allowlist resolver answers"; else bad "DNS through the allowlist resolver" "no answer"; fi
if g dig +tries=1 +time=3 @1.1.1.1 allowed.test A >/dev/null 2>&1; then bad "direct DNS to 1.1.1.1" "got a reply"; else ok "direct DNS (UDP) to an outside resolver is blocked"; fi
if g dig +tcp +tries=1 +time=3 @1.1.1.1 allowed.test A >/dev/null 2>&1; then bad "direct DNS over TCP to 1.1.1.1" "got a reply"; else ok "direct DNS (TCP) to an outside resolver is blocked"; fi

echo "Allowlist changes reach the running proxy"
# The rig's apply, as `devvm allow` would run it.
apply() { DEVVM_NET="${RIG_NET:-devvmrig0}" DEVVM_SUBNET="${RIG_SUBNET:-10.99.0.0/24}" DEVVM_PROXY_IP="$PROXY_IP" \
  DEVVM_PROXY_DNS=127.0.0.1:5399 /usr/local/lib/devvm/devvm-host-network apply >/dev/null 2>&1; }
started() { systemctl show -p ActiveEnterTimestampMonotonic --value devvm-proxy.service; }
# hpid: a guest connection that stays open (TLS handshake done, then idle).
t0="$(started)"; apply
if [ "$(started)" = "$t0" ]; then ok "re-applying an unchanged list leaves the proxy alone"; else bad "unchanged re-apply" "proxy was restarted"; fi
g timeout 60 openssl s_client -connect 1.2.3.4:443 -servername allowed.test -quiet < <(sleep 55) >/dev/null 2>&1 & hpid=$!
sleep 3
echo example.org >> /etc/devvm/allowlist.local; apply; sleep 1
if [ "$(started)" = "$t0" ] && kill -0 "$hpid" 2>/dev/null; then ok "adding a host reloads; an open connection survives"; else bad "adding a host" "proxy restarted or the open connection died"; fi
sed -i '/^example\.org$/d' /etc/devvm/allowlist.local; apply; sleep 2
if [ "$(started)" != "$t0" ]; then ok "removing a host restarts the proxy"; else bad "removing a host" "proxy was not restarted"; fi
if kill -0 "$hpid" 2>/dev/null; then bad "removing a host cuts open connections" "the connection is still open"; kill "$hpid" 2>/dev/null; else ok "removing a host cuts open connections"; fi
expect "the proxy works after the restart"                     200 https://allowed.test/
if DEVVM_NET=x DEVVM_PROXY_DNS=127.0.0.1:5399 bash -c 'rm -f /usr/local/lib/devvm/.egress-rig; /usr/local/lib/devvm/devvm-host-network apply' >/dev/null 2>&1; then bad "DEVVM_PROXY_DNS outside the rig" "accepted"; else ok "DEVVM_PROXY_DNS is refused outside the rig"; fi
touch /usr/local/lib/devvm/.egress-rig

echo "One project cannot take every proxy connection"
# Idle connections to the HTTPS port count while the proxy waits up to 5s for
# a ClientHello, so the holder fills its project's quota without any traffic.
# The proxy may accept queued connections in any order, so count, not rank.
cap="$(sed -n 's/.*sc0_conn_cur gt \([0-9][0-9]*\).*/\1/p' /etc/devvm/haproxy.cfg | head -n1)"
[ -n "$cap" ] || { echo "no per-project cap (sc0_conn_cur gt N) in /etc/devvm/haproxy.cfg" >&2; exit 1; }
held="$(mktemp -d)"
g python3 -c 'import csv,ipaddress,os,re,socket,sys,time
cap,d=int(sys.argv[1]),sys.argv[2]
key=ipaddress.IPv4Network(sys.argv[3],strict=False).network_address
def snapshot(phase):
  try:
    with socket.socket(socket.AF_UNIX) as stats:
      stats.settimeout(0.25)
      stats.connect("/run/devvm-proxy-applied/usage.sock")
      stats.sendall(f"show stat;show table devvm_per_project key {key}\n".encode())
      stats.shutdown(socket.SHUT_WR)
      with stats.makefile() as stream: reply=stream.read()
    row=next(row for row in csv.DictReader(reply.removeprefix("# ").splitlines())
             if row["pxname"]=="devvm_https" and row["svname"]=="FRONTEND")
    count=re.search(r"\bconn_cur=(\d+)",reply)
    print(phase,"elapsed",round(time.monotonic()-start,3),
          "conn_cur",count[1] if count else 0,
          "dcon",row["dcon"],"dreq",row["dreq"],file=sys.stderr)
  except (OSError,KeyError,StopIteration) as exc:
    print(phase,"quota counter unavailable:",repr(exc),file=sys.stderr)
start=time.monotonic()
snapshot("before")
conns=[socket.create_connection(("1.2.3.4",443),timeout=3) for _ in range(cap+1)]
for s in conns: s.setblocking(False)
def is_open(s):
  try: return s.recv(1)!=b""
  except BlockingIOError: return True
  except OSError: return False
time.sleep(1)
snapshot("first")
open(d+"/first","w").write(str(sum(map(is_open,conns))))
end=time.monotonic()+15
while not os.path.exists(d+"/done") and time.monotonic()<end: time.sleep(0.05)
snapshot("held")
open(d+"/held","w").write(str(sum(map(is_open,conns))))' "$cap" "$held" "${RIG_SUBNET:-10.99.0.0/24}" 2>"$held/counters" & holder=$!
for _ in $(seq 100); do [ -e "$held/first" ] && break; sleep 0.1; done
other="$("$RIG" run2 curl --cacert /run/devvm-rig/cert -sS -o /dev/null --max-time 3 -w '%{http_code}' \
  --resolve allowed.test:443:1.2.3.4 https://allowed.test/ 2>/dev/null)"
touch "$held/done"; wait "$holder"
if [ "$(cat "$held/first" 2>/dev/null)" = "$cap" ]; then ok "of $((cap+1)) connections from one project, only the cap of $cap stay open"
else bad "a connection over the per-project cap" "$(cat "$held/first" 2>/dev/null || echo '?') of $((cap+1)) open, expected $cap"; fi
if [ "${other:-000}" = 200 ]; then ok "another project still connects while the first is at its cap"
else bad "another project while the first is at its cap" "expected HTTP 200, got ${other:-000}"; fi
if [ "$(cat "$held/held" 2>/dev/null)" = "$cap" ]; then ok "the capped project's connections stayed open throughout"
else bad "the capped project's connections stayed open" "$(cat "$held/held" 2>/dev/null || echo '?')/$cap open; the check above may prove nothing"; fi
cat "$held/counters"
rm -rf "$held"; sleep 1
expect "the first project connects again once it drops them"   200 https://allowed.test/

echo "Fails closed"
systemctl stop devvm-proxy.service
expect "with the proxy stopped, an allowed host is unreachable" blocked https://allowed.test/
systemctl start devvm-proxy.service; sleep 1
expect "and reachable again once it is back"                    200 https://allowed.test/

echo
echo "$pass passed, $fail failed"
[ "${1:-}" != --down ] || "$RIG" down
[ "$fail" = 0 ]
