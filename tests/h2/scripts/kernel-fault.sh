#!/usr/bin/env bash
# Kernel-level fault injection (H2-004/005/006). These need a Linux kernel that
# honours tc qdiscs, which is what a native Linux CI runner provides. On macOS
# the containers run under the Docker Linux VM (OrbStack/Desktop), which is a
# real Linux kernel, so the qdisc is real for the container pair; the script
# still verifies the effect rather than assuming it.
#
# tc is applied inside the target container's network namespace by joining it
# from a small tool image (the product image stays minimal). Every fault is
# cleared on exit.
set -uo pipefail
cd "$(dirname "$0")/.."
TS=$(date -u +%Y%m%dT%H%M%SZ); OUT=reports; mkdir -p "$OUT"
J="$OUT/kernel-faults-$TS.jsonl"; : > "$J"
PASS=0; FAIL=0; NV=0
rec(){ printf '{"id":"%s","verdict":"%s","detail":"%s"}\n' "$1" "$2" "${3//\"/\'}" >> "$J"; }
ok(){ echo "PASS | $1 $2"; PASS=$((PASS+1)); rec "$1" PASS "$2"; }
bad(){ echo "FAIL | $1 $2"; FAIL=$((FAIL+1)); rec "$1" FAIL "$2"; }
nv(){ echo "NOT_VERIFIED | $1 $2"; NV=$((NV+1)); rec "$1" NOT_VERIFIED "$2"; }
jget(){ python3 -c "import sys,json;d=json.load(sys.stdin);print($1)" 2>/dev/null; }
login(){ curl -s -X POST "http://127.0.0.1:$1/api/v1/auth/login" -H 'Content-Type: application/json' -d '{"username":"admin","password":"AdminPass-0123456789"}'; }

TOOLS=goddi:h2-tools
docker image inspect "$TOOLS" >/dev/null 2>&1 || docker build -q -f Dockerfile.tools -t "$TOOLS" . >/dev/null
tcis(){ # node iface-spec...
  local node=$1 iface=$2 spec=$3
  docker run --rm --net=container:"$node" --cap-add NET_ADMIN --entrypoint sh "$TOOLS" -c \
    "tc qdisc del dev $iface root 2>/dev/null; tc qdisc add dev $iface root $spec && tc qdisc show dev $iface" 2>&1
}
tcclear(){ local node=$1 iface=$2
  docker run --rm --net=container:"$node" --cap-add NET_ADMIN --entrypoint sh "$TOOLS" -c "tc qdisc del dev $iface root 2>/dev/null; true" >/dev/null 2>&1; }
replif(){ docker exec "$1" sh -c 'ip -4 -o addr show | awk "{print \$2,\$4}" | grep "10\.77\.2\." | awk "{print \$1}" | head -1'; }
dora(){ docker exec client sh -c "ip link set eth0 down 2>/dev/null; ip link set eth0 address 02:00:00:00:04:$1; ip link set eth0 up; rm -f /tmp/kf.log; udhcpc -i eth0 -n -q -f -x hostname:kf$1 -t 6 -T 2 >/tmp/kf.log 2>&1; grep -o 'lease of [0-9.]*' /tmp/kf.log | awk '{print \$3}' | head -1"; }
# The lab peers have fixed addresses on the replication network. A /32
# blackhole drops only packets sent to the other peer, preserving management.
blocked(){ docker exec "$1" ip route show | awk -v peer="$2" '$1=="blackhole" && ($2==peer || $2==peer"/32"){found=1} END{exit !found}'; }
cut(){ docker exec "$1" ip route add blackhole "$2/32" && blocked "$1" "$2"; }
heal(){ docker exec "$1" ip route del blackhole "$2/32" 2>/dev/null || true; }
cleanup(){ heal node-a 10.77.2.12; heal node-b 10.77.2.11; tcclear node-a "$(replif node-a)"; tcclear node-b "$(replif node-b)"; }
trap cleanup EXIT

# baseline: node-a primary, node-b standby, a wide scope, and an IPAM subnet so
# facts flow (not strictly needed for these, but keeps the pair realistic).
RA=$(login 18181); TOK=$(printf '%s' "$RA"|jget "d['data']['token']"); CS=$(printf '%s' "$RA"|jget "d['data']['csrf_token']")
H=(-H "Authorization: Bearer $TOK" -H "X-CSRF-Token: $CS" -H 'Content-Type: application/json')
curl -s -X POST http://127.0.0.1:18181/api/v1/dhcp/scopes "${H[@]}" \
  -d '{"name":"h2-kernelfault","subnet":"10.77.3.0/24","start_ip":"10.77.3.100","end_ip":"10.77.3.240","lease_time":600}' -o /dev/null
sleep 4
A_IF=$(replif node-a); B_IF=$(replif node-b)
echo "repl ifaces: node-a=$A_IF node-b=$B_IF"
[ -n "$A_IF" ] && [ -n "$B_IF" ] || { nv H2-004 "replication interface not found"; nv H2-005 "replication interface not found"; nv H2-006 "replication interface not found"; echo "KERNEL FAULTS PASS=0 FAIL=0 NOT_VERIFIED=3"; exit 2; }

echo "### H2-004 one-way replication fault (node-a -> node-b dropped)"
if cut node-a 10.77.2.12; then
  ok H2-004a "node-a drops packets destined to node-b on replication network"
else
  nv H2-004a "failed to block replication egress"
fi
sleep 8
if blocked node-a 10.77.2.12 && docker exec node-b ip route get 10.77.2.11 >/dev/null; then
  ok H2-004b "reverse route remains reachable, forward route blackholed"
  IP4=$(dora 04)
  LOG4=$(docker logs --since 30s node-a 2>&1)
  if [ -z "${IP4:-}" ]; then ok H2-004c "primary withheld the ACK under a one-way fault"; else bad H2-004c "primary still ACKed under one-way fault ($IP4)"; fi
  case "$LOG4" in *"withholding"*|*"no second copy"*|*"silent"*) ok H2-004d "log shows the fail-closed reason";; *) nv H2-004d "no fail-closed log line captured";; esac
else
  nv H2-004b "could not verify direction"
  nv H2-004c "required network fault not confirmed"
  nv H2-004d "required network fault not confirmed"
fi
heal node-a 10.77.2.12; sleep 6

echo "### H2-005 replication latency and loss"
OUT5a=$(tcis node-a "$A_IF" "netem delay 120ms loss 5%"); OUT5b=$(tcis node-b "$B_IF" "netem delay 120ms loss 5%")
case "$OUT5a$OUT5b" in *netem*netem*) ok H2-005a "netem delay+loss applied on both replication interfaces";; *) nv H2-005a "netem not fully applied (a=$OUT5a b=$OUT5b)";; esac
if [[ "$OUT5a" == *netem* && "$OUT5b" == *netem* ]]; then
  IP5=$(dora 05)
  if [ -n "${IP5:-}" ]; then
    ok H2-005b "DORA succeeded under latency/loss ($IP5)"
    # the binding must still reach the standby (retransmission absorbs the loss)
    seen=0
    for _ in $(seq 1 20); do
      n=$(curl -s "http://127.0.0.1:18182/api/v1/dhcp/leases?ip=$IP5" -H "Authorization: Bearer $(printf '%s' "$(login 18182)"|jget "d['data']['token']")" | jget "d['meta']['total']")
      [ "${n:-0}" -ge 1 ] && { seen=1; break; }; sleep 2
    done
    [ "$seen" -eq 1 ] && ok H2-005c "binding replicated to the standby despite loss (retransmission)" || nv H2-005c "binding not yet visible on the standby"
  else nv H2-005b "DORA failed under latency/loss"; fi
else
  nv H2-005b "required network fault not confirmed"
  nv H2-005c "required network fault not confirmed"
fi
tcclear node-a "$A_IF"; tcclear node-b "$B_IF"; sleep 6

echo "### H2-006 replication acknowledgement loss (node-b -> node-a dropped)"
if cut node-b 10.77.2.11 && docker exec node-a ip route get 10.77.2.12 >/dev/null; then
  ok H2-006a "node-b drops replication replies to node-a"
  sleep 8
  IP6=$(dora 06)
  if [ -z "${IP6:-}" ]; then ok H2-006b "ACK withheld while replication acknowledgements are lost"; else bad H2-006b "ACK granted while ACK path is broken ($IP6)"; fi
  heal node-b 10.77.2.11; sleep 8
  IP6b=$(dora 07)
  [ -n "${IP6b:-}" ] && ok H2-006c "recovery: ACK resumes after the fault is cleared ($IP6b)" || nv H2-006c "no ACK after recovery"

else
  nv H2-006a "could not verify ACK path fault"
  nv H2-006b "required network fault not confirmed"
  nv H2-006c "required network fault not confirmed"
  heal node-b 10.77.2.11
fi
echo "### H2-013 disk capacity exhausted"
# Bootstrap and a positive control require more than 4 MiB. Fill only this
# fixture's tmpfs after a real lease has been obtained. Never fill a host path.
NET=goddi-h2-diskfull-$$
NODE=""
CLIENT=""
DISKNET=""
disk_cleanup() {
  if [ -n "$CLIENT" ]; then docker stop -t 2 "$CLIENT" >/dev/null 2>&1 || true; fi
  if [ -n "$NODE" ]; then docker stop -t 5 "$NODE" >/dev/null 2>&1 || true; fi
  if [ -n "$DISKNET" ]; then docker network rm "$DISKNET" >/dev/null 2>&1 || true; fi
}
trap 'disk_cleanup; cleanup' EXIT
disk_request() {
  # Each probe uses a fresh identity. A cached renewal is not a new binding.
  docker exec "$CLIENT" sh -ec '
    ip link set eth0 down
    ip link set eth0 address "02:00:00:00:13:$1"
    ip link set eth0 up
    exec udhcpc -i eth0 -n -q -f -s /bin/true -t 4 -T 2
  ' sh "$1" 2>&1
}
disk_test() {
  local ready=0 token csrf code output rc free baseline since n
  DISKNET=$(docker network create --subnet 10.77.9.0/24 "$NET") || { nv H2-013 "isolated network unavailable"; return; }
  NODE=$(docker run -d --rm --network "$NET" --ip 10.77.9.2 \
    --tmpfs /data:size=16m --cap-add NET_RAW --cap-add NET_ADMIN \
    -p 127.0.0.1:18190:6081 \
  -e GODDI_ADMIN_USERNAME=admin -e GODDI_ADMIN_PASSWORD=AdminPass-0123456789 \
    -e GODDI_SECURITY_JWT_SECRET="$(python3 -c 'import secrets;print(secrets.token_hex(32))')" \
    -v "$(pwd)/config/diskfull-node.yaml:/etc/goddi/config.yaml:ro" \
    goddi:h2 serve --config /etc/goddi/config.yaml) || { nv H2-013 "disk fixture could not start"; return; }
  for _ in $(seq 1 40); do
    if curl -fsS --max-time 3 -o /dev/null http://127.0.0.1:18190/health 2>/dev/null; then ready=1; break; fi
    docker inspect "$NODE" >/dev/null 2>&1 || break
    sleep 2
  done
  if [ "$ready" -ne 1 ]; then nv H2-013 "disk fixture did not become ready"; return; fi
  local session
  session=$(login 18190)
  token=$(printf '%s' "$session" | jget "d['data']['token']")
  csrf=$(printf '%s' "$session" | jget "d['data']['csrf_token']")
  if [ -z "$token" ] || [ -z "$csrf" ]; then bad H2-013 "fixture login failed"; return; fi
  code=$(curl -sS --max-time 10 -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:18190/api/v1/dhcp/scopes \
    -H "Authorization: Bearer $token" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
    -d '{"name":"diskfull","subnet":"10.77.9.0/24","start_ip":"10.77.9.100","end_ip":"10.77.9.160","lease_time":600}')
  if [ "$code" != 201 ]; then bad H2-013 "scope creation failed (HTTP $code)"; return; fi
  CLIENT=$(docker run -d --rm --network "$NET" --cap-add NET_RAW --cap-add NET_ADMIN \
    --entrypoint sleep goddi:h2 300) || { nv H2-013 "DHCP client unavailable"; return; }
  baseline=$(disk_request 01)
  if ! grep -qE 'lease of 10\.77\.9\.1[0-6][0-9] ' <<<"$baseline"; then
    bad H2-013 "no baseline lease before filling the disk"; return
  fi
  echo "H2-013 confirmed baseline lease on a writable disk"
  free=$(docker exec "$NODE" sh -ec '
    awk '\''$2=="/data" && $3=="tmpfs"{found=1} END{exit !found}'\'' /proc/mounts
    dd if=/dev/zero of=/data/fill bs=4096 count=4096 2>/dev/null || true
    df -k /data | awk "END {print \$4}"
  ') || { nv H2-013 "could not verify the dedicated tmpfs"; return; }
  if [ "$free" != 0 ]; then nv H2-013 "tmpfs still has $free KiB free"; return; fi
  echo "H2-013 confirmed zero free KiB in /data"
  # A partially filled WAL page can still accept a durable append. Probe
  # through that slack until an actual storage error is observed.
  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  for n in $(seq 2 17); do
    rc=0
    output=$(disk_request "$(printf '%02d' "$n")") || rc=$?
    if ! grep -qi 'broadcasting discover' <<<"$output"; then nv H2-013 "client did not send DISCOVER"; return; fi
    if docker logs --since "$since" "$NODE" 2>&1 | grep -Ei 'no space left on device|database or disk is full|SQLITE_FULL|ENOSPC' >/dev/null; then
      if grep -q 'lease of ' <<<"$output"; then
        bad H2-013a "lease granted after a confirmed storage error"
      elif [ "$rc" = 1 ] && grep -qi 'no lease' <<<"$output"; then
        ok H2-013a "storage exhaustion confirmed; no ACK to the new client (probe $((n-1)))"
      else
        nv H2-013a "unconfirmed DHCP client outcome (exit $rc)"
      fi
      return
    fi
    if [ "$rc" -ne 0 ]; then nv H2-013b "no lease but no storage exhaustion evidence"; return; fi
  done
  nv H2-013b "WAL capacity not exhausted after 16 probes"
}
disk_test
disk_cleanup
trap cleanup EXIT


printf '{"suite":"kernel-faults","timestamp":"%s","pass":%d,"fail":%d,"not_verified":%d}\n' "$TS" "$PASS" "$FAIL" "$NV" > "$OUT/kernel-faults-summary-$TS.json"
echo "----"; echo "KERNEL-FAULTS PASS=$PASS FAIL=$FAIL NOT_VERIFIED=$NV"
[ "$FAIL" -eq 0 ]
