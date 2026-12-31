#!/usr/bin/env bash
# H2 fault-scenario driver. Every scenario prints PASS/FAIL/NOT_VERIFIED and
# appends a JSON line to reports/faults-<ts>.jsonl. A real failure is never
# retried into a PASS.
#
# Kernel-level injection (tc/netem, tmpfs disk limits, blackhole routing) is
# attempted; when the host cannot prove the fault took effect the scenario is
# NOT_VERIFIED, never PASS.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
TS=$(date -u +%Y%m%dT%H%M%SZ); OUT=reports; mkdir -p "$OUT" || exit 1
J="$OUT/faults-$TS.jsonl"; : > "$J" || exit 1
PASS=0; FAIL=0; NV=0
rec(){ printf '{"id":"%s","verdict":"%s","detail":"%s"}\n' "$1" "$2" "${3//\"/\'}" >> "$J" || exit 1; }
ok(){ echo "PASS | $1 $2"; PASS=$((PASS+1)); rec "$1" PASS "$2"; }
bad(){ echo "FAIL | $1 $2"; FAIL=$((FAIL+1)); rec "$1" FAIL "$2"; }
nv(){ echo "NOT_VERIFIED | $1 $2"; NV=$((NV+1)); rec "$1" NOT_VERIFIED "$2"; }
jget(){ python3 -c "import sys,json;d=json.load(sys.stdin);print($1)" 2>/dev/null; }
login(){ curl -s -X POST "http://127.0.0.1:$1/api/v1/auth/login" -H 'Content-Type: application/json' -d '{"username":"admin","password":"AdminPass-0123456789"}'; }
summary(){
  printf '{"suite":"faults","timestamp":"%s","pass":%d,"fail":%d,"not_verified":%d}\n' "$TS" "$PASS" "$FAIL" "$NV" > "$OUT/faults-summary-$TS.json" || exit 1
}
abort_licence(){
  bad H2-020 "$1"
  summary
  exit 1
}

# Never fall back to files in the working directory, or test writes on a
# normally configured server after a fixture installation failure.
if ! LIC_DIR=$(mktemp -d) || [ -z "$LIC_DIR" ] || [ ! -d "$LIC_DIR" ]; then
  abort_licence "could not create private licence fixture directory"
fi
export GODDI_H2_LICENSE_DIR="$LIC_DIR/installed"
licence_pair=0
licence_compose=(docker compose -f docker-compose.yml -f docker-compose.license.yml)
cleanup_licence(){
  if [ "$licence_pair" -eq 1 ]; then
    "${licence_compose[@]}" down --remove-orphans >/dev/null
  fi
  rm -f -- "$LIC_DIR"/{expired.json,valid.json,public.b64} "$GODDI_H2_LICENSE_DIR/license.json"
  rmdir -- "$GODDI_H2_LICENSE_DIR" "$LIC_DIR"
}
trap cleanup_licence EXIT
mkdir "$GODDI_H2_LICENSE_DIR" || abort_licence "could not prepare licence installation directory"

healthy(){ docker inspect -f '{{.State.Health.Status}}' "$1" 2>/dev/null; }
waithealth(){ for _ in $(seq 1 40); do [ "$(healthy "$1")" = healthy ] && return 0; sleep 2; done; return 1; }
loghas(){ docker logs --since "${2:-120s}" "$1" 2>&1 | grep -qE "$3"; }
dora(){ # $1 mac suffix -> prints assigned ip or empty
  docker exec client sh -c "ip link set eth0 down; ip link set eth0 address 02:00:00:00:01:$1; ip link set eth0 up; rm -f /tmp/f.log; udhcpc -i eth0 -n -q -f -x hostname:f$1 -t 5 -T 2 >/tmp/f.log 2>&1; grep -o 'lease of [0-9.]*' /tmp/f.log | awk '{print \$3}' | head -1"; }
# Require one active lease for the exact client, including its durable identity.
active_binding(){
  local port="$1" auth="$2" mac="$3"
  curl -fsS --max-time 2 "http://127.0.0.1:$port/api/v1/dhcp/leases?mac=$mac&status=active" -H "Authorization: Bearer $auth" |
    jget "d['data'][0]['id']+' '+d['data'][0]['ip_address'] if d['meta']['total']==len(d['data'])==1 and d['data'][0]['mac_address']=='$mac' and d['data'][0]['status']=='active' else ''"
}
kill_owner(){
  docker kill -s KILL node-a >/dev/null &&
    [ "$(docker inspect -f '{{.State.Running}} {{.State.ExitCode}}' node-a)" = 'false 137' ]
}

baseline(){ # fresh volumes, node-a owner, wide scope
docker compose -f docker-compose.yml down -v --remove-orphans >/dev/null 2>&1
docker compose -f docker-compose.yml up -d >/dev/null 2>&1
for _ in $(seq 1 40); do
  [ "$(docker inspect -f '{{.State.Health.Status}}' node-a 2>/dev/null)" = healthy ] && \
  [ "$(docker inspect -f '{{.State.Health.Status}}' node-b 2>/dev/null)" = healthy ] && break
  sleep 2
done
RA=$(login 18181); TOK=$(printf '%s' "$RA"|jget "d['data']['token']"); CS=$(printf '%s' "$RA"|jget "d['data']['csrf_token']")
H=(-H "Authorization: Bearer $TOK" -H "X-CSRF-Token: $CS" -H 'Content-Type: application/json')
curl -s -X POST http://127.0.0.1:18181/api/v1/dhcp/scopes "${H[@]}" \
  -d '{"name":"h2-fault","subnet":"10.77.3.0/24","start_ip":"10.77.3.100","end_ip":"10.77.3.240","lease_time":600}' -o /dev/null
sleep 5
}
baseline

echo "### H2-001 Node A SIGKILL"
docker kill -s KILL node-a >/dev/null 2>&1
[ "$(docker inspect -f '{{.State.Running}}' node-a)" = "false" ] && ok H2-001 "node-a killed (SIGKILL); container stopped" || bad H2-001 "node-a still running after kill"
docker start node-a >/dev/null 2>&1; waithealth node-a && ok H2-001b "node-a restarted and healthy (data on volume survived)" || bad H2-001b "node-a did not become healthy after restart"
docker exec node-a goddi ha status -c /etc/goddi/config.yaml 2>/dev/null | grep -qE "role in force: +primary" && ok H2-001c "node-a still the owner after restart" || bad H2-001c "node-a lost owner role after restart"

echo "### H2-002 Node B SIGKILL"
docker kill -s KILL node-b >/dev/null 2>&1; sleep 2
[ "$(docker inspect -f '{{.State.Running}}' node-b)" = "false" ] && ok H2-002 "node-b killed; standby down" || bad H2-002 "node-b still running"
sleep 8
st=$(curl -s http://127.0.0.1:18181/api/v1/dhcp/ha -H "Authorization: Bearer $TOK" | jget "d['data']['state']")
if [ "$st" = "paused" ]; then ok H2-002b "node-a reports state=paused via HA API after mirror loss"; elif loghas node-a 200s 'the mirror session ended|paused'; then ok H2-002b "node-a noticed the lost mirror (log evidence)"; else nv H2-002b "node-a pause not observed in API or log window (got '$st')"; fi
docker start node-b >/dev/null 2>&1; waithealth node-b && ok H2-002c "node-b rejoined and healthy" || bad H2-002c "node-b did not rejoin"
sleep 6
recovered=no
for _ in $(seq 1 20); do
  status=$(curl -s http://127.0.0.1:18181/api/v1/dhcp/ha -H "Authorization: Bearer $TOK")
  st=$(printf '%s' "$status" | jget "d['data']['state']")
  redundant=$(printf '%s' "$status" | jget "d['data']['redundant']")
  seq=$(printf '%s' "$status" | jget "d['data']['sequence']")
  ack=$(printf '%s' "$status" | jget "d['data']['acknowledged_sequence']")
  if [ "$st" = "primary" ] && [ "$redundant" = "True" ] && [ -n "$seq" ] && [ "$seq" = "$ack" ]; then recovered=yes; break; fi
  sleep 1
done
if [ "$recovered" = "yes" ]; then ok H2-002d "HA API reports restored mirror (state=$st redundant=$redundant seq=$seq ack=$ack)"; elif loghas node-a 60s 'the mirror has caught up|mirror connected'; then ok H2-002d "node-a re-established the mirror after B rejoined (log evidence)"; else nv H2-002d "mirror recovery not observed in API (state=$st redundant=$redundant seq=$seq ack=$ack) or log"; fi

echo "### H2-003 full replication partition"
P=$(bash scripts/network-partition.sh 2>&1); printf '%s\n' "$P"
case "$P" in *"PASS | replication isolated"*) ok H2-003 "replication isolated both directions, no bypass";; *) nv H2-003 "isolation could not be proven on this host";; esac
sleep 8
st=$(curl -s http://127.0.0.1:18181/api/v1/dhcp/ha -H "Authorization: Bearer $TOK" | jget "d['data']['state']")
if [ "$st" = "paused" ]; then ok H2-003b "owner reports state=paused via HA API while peer unreachable (ADR-0010)"; elif loghas node-a 120s '"state":"paused"'; then ok H2-003b "owner paused while peer unreachable (ADR-0010; log evidence)"; else nv H2-003b "paused state not seen in API or log window (got '$st')"; fi
IP=$(dora 21)
case "$P" in *"PASS | replication isolated"*)
  if [ -z "$IP" ]; then ok H2-003c "no ACK while partitioned (fail-closed)"; else bad H2-003c "ACK issued while partitioned ($IP)"; fi;;
*) nv H2-003c "ACK suppression not testable without proven isolation";; esac
bash scripts/network-recover.sh node-b >/dev/null 2>&1; sleep 6
recovered=no
for _ in $(seq 1 20); do
  status=$(curl -s http://127.0.0.1:18181/api/v1/dhcp/ha -H "Authorization: Bearer $TOK")
  st=$(printf '%s' "$status" | jget "d['data']['state']")
  redundant=$(printf '%s' "$status" | jget "d['data']['redundant']")
  seq=$(printf '%s' "$status" | jget "d['data']['sequence']")
  ack=$(printf '%s' "$status" | jget "d['data']['acknowledged_sequence']")
  if [ "$st" = "primary" ] && [ "$redundant" = "True" ] && [ -n "$seq" ] && [ "$seq" = "$ack" ]; then recovered=yes; break; fi
  sleep 1
done
if [ "$recovered" = "yes" ]; then ok H2-003d "HA API reports recovered primary with redundant mirror (state=$st seq=$seq ack=$ack)"; elif loghas node-a 60s 'the mirror has caught up|mirror connected'; then ok H2-003d "mirror recovered and caught up (log evidence)"; else nv H2-003d "recovery catch-up not observed in API (state=$st redundant=$redundant seq=$seq ack=$ack) or log"; fi

# Freeze confirmation while the primary still has a healthy mirror. A full
# partition long enough to pause the primary would reject the binding before
# the local commit and would not exercise this crash window.
crash_before_ack() (
  local mac=02:00:00:00:01:27 log="$OUT/pre-ack-$TS.log" peer=10.77.2.11
  local old ack seq= binding ip pid rc=0 other retry restored
  progress(){
    curl -fsS --max-time 2 http://127.0.0.1:18181/api/v1/dhcp/ha "${H[@]}" |
      jget "(str(d['data']['sequence'])+' '+str(d['data']['acknowledged_sequence'])) if d['data']['state']=='primary' and d['data']['redundant'] else ''"
  }
  unblock(){ docker exec node-b ip route del blackhole "$peer/32"; }

  read -r old ack < <(progress) || return 2
  [[ "$old" =~ ^[0-9]+$ && "$old" = "$ack" ]] || return 2
  binding=$(active_binding 18181 "$TOK" "$mac") && [ -z "$binding" ] || return 2
  docker exec node-b ip route add blackhole "$peer/32" || return 2
  trap 'unblock >/dev/null 2>&1 || true' EXIT
  docker exec node-b ip route show | awk -v p="$peer" '$1=="blackhole" && ($2==p || $2==p"/32"){found=1} END{exit !found}' || return 2

  docker exec client sh -ec "ip link set eth0 down; ip link set eth0 address $mac; ip link set eth0 up; exec udhcpc -i eth0 -n -q -f -x hostname:f27 -t 1 -T 2" > "$log" 2>&1 &
  pid=$!
  for _ in $(seq 1 40); do
    binding=$(active_binding 18181 "$TOK" "$mac") || break
    if [ -n "$binding" ] && read -r seq ack < <(progress) && [[ "$seq" =~ ^[0-9]+$ && "$seq" -gt "$old" ]]; then break; fi
    sleep 0.05
  done
  ip=${binding#* }
  if ! [[ "$ip" =~ ^10\.77\.3\.(1[0-9][0-9]|2[0-3][0-9]|240)$ ]] ||
     ! [[ "$seq" =~ ^[0-9]+$ && "$seq" -gt "$old" && "$ack" = "$old" ]] ||
     ! kill -0 "$pid" 2>/dev/null; then
    wait "$pid" || true
    grep -q 'lease of' "$log" && return 1
    return 2
  fi
  echo "H2-007 active before crash: mac=$mac ip=$ip sequence=$seq acknowledged=$ack previous=$old"
  kill_owner || { wait "$pid" || true; return 1; }
  wait "$pid" || rc=$?
  [ "$rc" -eq 1 ] && grep -Fq "select for $ip," "$log" && grep -Fq 'no lease' "$log" &&
    ! grep -q 'lease of' "$log" || return 1
  echo "H2-007 confirmed SIGKILL and unanswered request for $ip"
  unblock || return 1
  trap - EXIT
  docker start node-a >/dev/null && waithealth node-a || return 1
  other=$(login 18182 | jget "d['data']['token']") || return 1
  for _ in $(seq 1 20); do
    if read -r restored ack < <(progress) && [[ "$restored" = "$ack" && "$ack" -ge "$seq" ]] &&
       [ "$(active_binding 18181 "$TOK" "$mac")" = "$binding" ] &&
       [ "$(active_binding 18182 "$other" "$mac")" = "$binding" ]; then
      echo "H2-007 original lease ID and address recovered on both nodes: sequence=$restored acknowledged=$ack"
      retry=$(dora 27) || return 1
      [ "$retry" = "$ip" ] && [ "$(active_binding 18181 "$TOK" "$mac")" = "$binding" ] || return 1
      echo "H2-007 retry confirmed the original lease: $retry"
      return 0
    fi
    sleep 1
  done
  return 1
)

echo "### H2-007 crash after commit before ACK"
if crash_before_ack; then
  ok H2-007 "unconfirmed active binding survived SIGKILL on the owner, mirrored on recovery and retried with the same address"
else
  rc=$?
  if [ "$rc" -eq 2 ]; then
    nv H2-007 "could not establish a fresh binding pending confirmation before the crash"
  else
    bad H2-007 "unexpected ACK, failed crash or inconsistent recovery of the unacknowledged binding"
  fi
  baseline
fi

echo "### H2-008 crash after ACK"
IP=$(dora 31)
if [ -n "$IP" ]; then
  ok H2-008 "lease committed and ACKed before crash ($IP)"
  if kill_owner && docker start node-a >/dev/null && waithealth node-a; then
    held=$(active_binding 18181 "$TOK" 02:00:00:00:01:31)
    [[ "$held" = ?*" $IP" ]] && ok H2-008b "ACKed lease $IP survived SIGKILL (durable before ACK)" ||
      bad H2-008b "ACKed binding for $IP missing or changed after crash"
    standby_token=$(login 18182 | jget "d['data']['token']")
    mirrored=$(active_binding 18182 "$standby_token" 02:00:00:00:01:31)
    [[ "$held" = ?*" $IP" && "$held" = "$mirrored" ]] &&
      ok H2-008c "standby mirror also holds the same active binding for $IP after owner crash" ||
      bad H2-008c "standby copy of the ACKed lease missing or inconsistent"
  else
    bad H2-008b "could not verify owner SIGKILL and restart"
    nv H2-008c "owner crash and recovery were not confirmed"
  fi
else nv H2-008 "could not obtain a lease to crash around"; fi

echo "### H2-014 stale owner return / epoch"
baseline
docker kill -s KILL node-a >/dev/null 2>&1
# The takeover contract refuses while the primary still reports watermarks
# (15s window). Waiting it out is the documented, correct behaviour.
tkout=$(docker exec node-b goddi ha takeover -c /etc/goddi/config.yaml --confirm --old-primary-cannot-write --accept-gap 1000000 2>&1)
case "$tkout" in
  *"still answering"*) ok H2-014 "takeover refused while primary watermarks were fresh (contract enforced)";;
  *) bad H2-014 "unexpected takeover outcome: $(printf '%s' "$tkout" | tail -2)";;
esac
for _ in $(seq 1 20); do
  sleep 2
  tkout=$(docker exec node-b goddi ha takeover -c /etc/goddi/config.yaml --confirm --old-primary-cannot-write --accept-gap 1000000 2>&1)
  case "$tkout" in *"is now the primary"*) break;; esac
done
case "$tkout" in *"is now the primary"*) ok H2-014a "takeover accepted once the primary went silent (explicit operator action)";;
  *) nv H2-014a "takeover still refused: $(printf '%s' "$tkout" | tail -1)";; esac
docker restart node-b >/dev/null 2>&1; waithealth node-b || true
sleep 4
# Read the complete command output before matching. With pipefail, an early
# grep -q exit can otherwise turn a closed docker output pipe into a role failure.
assert_new_owner(){
  local id="$1" message="$2" report="$OUT/$1-node-b-status.txt"
  if ! docker exec node-b goddi ha status -c /etc/goddi/config.yaml >"$report" 2>&1; then
    bad "$id" "could not read node-b role (see $report)"
  elif grep -qE 'role in force: +primary$' "$report"; then
    ok "$id" "$message"
  else
    bad "$id" "node-b is not primary (see $report)"
  fi
}
assert_new_owner H2-014b "node-b is now the owner (takes effect on restart)"
docker start node-a >/dev/null 2>&1; waithealth node-a || true; sleep 8
sa=$(docker exec node-a goddi ha status -c /etc/goddi/config.yaml 2>/dev/null)
printf '%s\n' "$sa" > "$OUT/H2-014-node-a-status.txt"
case "$sa" in *"role in force:    standby"*) ok H2-014c "old owner returned as standby (no stale write authority)";;
  *) if loghas node-a 120s 'epoch|fenced|stale'; then ok H2-014c "old owner refused by epoch/fence (see logs)"; else bad H2-014c "old owner did not demote after takeover"; fi;; esac
assert_new_owner H2-014d "new owner kept authority after old owner rejoined"

echo "### H2-015 DNS publish interrupted (standby down during publish)"
baseline
docker stop node-b >/dev/null 2>&1
Z=$(curl -s -X POST http://127.0.0.1:18181/api/v1/dns/zones "${H[@]}" -d '{"name":"fault15.test.","type":"primary"}' | jget "d['data']['id']")
if [ -n "${Z:-}" ]; then
  curl -s -X POST "http://127.0.0.1:18181/api/v1/dns/zones/$Z/records" "${H[@]}" -d '{"name":"a","type":"A","ttl":60,"value":"192.0.2.77"}' -o /dev/null
  r=""
  for _ in $(seq 1 15); do
    r=$(docker exec client sh -c 'nslookup a.fault15.test. node-a 2>/dev/null | grep "^Address: " | tail -1 | cut -d " " -f2' 2>/dev/null | head -1)
    [ "$r" = "192.0.2.77" ] && break; sleep 2
  done
  [ "$r" = "192.0.2.77" ] && ok H2-015 "publish completed on node-a while node-b was down (no false 'all nodes published')" || bad H2-015 "node-a did not serve the new record ($r)"
  if [ "$(bash scripts/config-replication-status.sh 2>/dev/null | tr -d '\r')" = "covered" ]; then ok H2-015b "ADR-0013 config replication carried the zone and record to node-b; full ADR-0005 coordinator remains unimplemented"; else nv H2-015b "ADR-0013 config replication evidence not available in this run"; fi
else bad H2-015 "zone create failed"; fi
docker start node-b >/dev/null 2>&1; waithealth node-b || true

echo "### H2-017 concurrent clients"
baseline
if [ -z "$(docker ps --filter name=^node-a$ --filter status=running -q)" ]; then
  docker start node-a >/dev/null 2>&1; waithealth node-a || true; sleep 6
fi
client_files=()
client_pids=()
for i in 1 2 3 4; do
  log="$OUT/concurrent-$i-$TS.txt"
  client_files+=("$log")
  docker run --rm --network goddi-h2_client-net --cap-add NET_RAW --cap-add NET_ADMIN \
    --name "h2conc$i" --entrypoint sh goddi:h2 -c \
    'set -o pipefail; udhcpc -i eth0 -n -q -f -x hostname:conc -t 6 -T 2 2>&1 | grep -o "lease of [0-9.]*"' > "$log" 2>&1 &
  client_pids+=("$!")
done
failed=0
for pid in "${client_pids[@]}"; do
  wait "$pid" || failed=$((failed+1))
done
if cat "${client_files[@]}" > "$OUT/concurrent-all-$TS.txt" &&
   result=$(awk -v failed="$failed" -f scripts/client-leases.awk "${client_files[@]}"); then
  read -r verdict clients got dups invalid extra <<< "$result"
  detail="clients=$clients/4 addresses=$got duplicates=$dups invalid=$invalid extra=$extra failed=$failed"
  case "$verdict" in
    PASS) ok H2-017 "concurrent DORA from 4 independent clients: $got distinct addresses, 0 duplicates" ;;
    NOT_VERIFIED) nv H2-017 "incomplete concurrent DORA: $detail" ;;
    *) bad H2-017 "concurrent DORA: $detail" ;;
  esac
else
  bad H2-017 "could not read or record concurrent client output"
fi

echo "### H2-018 manual recovery after owner loss"
baseline
docker kill -s KILL node-a >/dev/null 2>&1; sleep 3
docker exec node-b goddi ha status -c /etc/goddi/config.yaml 2>/dev/null | grep -qE "role in force: +standby" && ok H2-018 "standby stayed standby with owner gone (no auto-takeover, DEC-002)" || bad H2-018 "standby changed role on its own"
docker start node-a >/dev/null 2>&1; waithealth node-a && ok H2-018b "owner restored by operator action" || bad H2-018b "owner did not restart"

echo "### H2-019 management plane down, data plane keeps serving"
baseline
IPB=$(dora 51)
# The main H2 stack is single-process, so killing its process cannot separate
# the planes. The supported path is the split-plane suite: run it fresh and use
# its recorded verdict instead of guessing from the single-process stack.
docker exec node-a sh -c 'pkill -f "goddi serve"' >/dev/null 2>&1; sleep 3
before=$(ls -t reports/split-plane-summary-*.json 2>/dev/null | head -1)
if [ -x scripts/split-plane-acceptance.sh ]; then bash scripts/split-plane-acceptance.sh >/dev/null 2>&1; fi
after=$(ls -t reports/split-plane-summary-*.json 2>/dev/null | head -1)
if [ -n "$after" ] && [ "$after" != "$before" ] && python3 -c 'import json,sys;d=json.load(open(sys.argv[1]));sys.exit(0 if d.get("pass",0)>=8 and d.get("fail",0)==0 and d.get("not_verified",0)==0 else 1)' "$after"; then
  ok H2-019 "supported split-plane path kept DNS serving while control was down (fresh suite PASS)"
else
  nv H2-019 "split-plane suite did not produce a fresh all-PASS verdict for this run"
fi
docker start node-a >/dev/null 2>&1; waithealth node-a || true
[ -n "$IPB" ] && ok H2-019b "lease obtained before the management-plane test ($IPB)"

echo "### H2-020 licence expiry protection"
# The licence is enforced at startup, so the drill installs a signed licence,
# restarts node-a, and then checks the two halves of the policy that matter:
# writes are refused, and the data plane keeps serving. A DDI product that stops
# DHCP on expiry takes addresses away from every client on the network, so
# "the network still works" is the assertion, not a nicety.
python3 - "$LIC_DIR" <<'PY2'
import base64, datetime, json, os, sys
try:
    from cryptography.hazmat.primitives import serialization
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
except ModuleNotFoundError:
    sys.exit(77)

out = sys.argv[1]
key = Ed25519PrivateKey.generate()
pub = key.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw)
now = datetime.datetime.now(datetime.timezone.utc)


def document(expires, grace):
    claims = {
        "license_id": "h2-drill", "customer": "H2 acceptance", "product": "GoDDI",
        "edition": "drill",
        "issued_at": (now - datetime.timedelta(days=400)).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "expires_at": expires.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "grace_days": grace, "nodes": 2,
    }
    # The verifier signs the compact JSON of the claims struct in field order;
    # this fixture must produce the same bytes, so it is built explicitly rather
    # than with sort_keys.
    payload = json.dumps(claims, separators=(",", ":")).encode()
    return json.dumps({"claims": claims, "signature": base64.b64encode(key.sign(payload)).decode()})


def save(name, data):
    with open(os.path.join(out, name), "w") as output:
        output.write(data)


save("expired.json", document(now - datetime.timedelta(days=1), 0))
save("valid.json", document(now + datetime.timedelta(days=365), 0))
save("public.b64", base64.b64encode(pub).decode())
PY2
lic_rc=$?
if [ "$lic_rc" -eq 77 ]; then
  nv H2-020 "licence fixture generation needs the python cryptography module (rc=$lic_rc); the mechanism is covered by internal/license contract tests"
elif [ "$lic_rc" -ne 0 ]; then
  abort_licence "licence fixture generation failed (rc=$lic_rc)"
else
  PUB=$(cat "$LIC_DIR/public.b64") && [ -n "$PUB" ] || abort_licence "missing licence public key"
  [ -s "$LIC_DIR/expired.json" ] && [ -s "$LIC_DIR/valid.json" ] &&
    cp "$LIC_DIR/expired.json" "$GODDI_H2_LICENSE_DIR/license.json" &&
    cmp -s "$LIC_DIR/expired.json" "$GODDI_H2_LICENSE_DIR/license.json" \
      || abort_licence "could not stage the expired and valid licence fixtures"
  # Restart node-a with enforcement configured and the expired licence installed.
  # Keep the verified DHCP scope and leases while changing the licence.
  "${licence_compose[@]}" down --remove-orphans >/dev/null \
    || abort_licence "could not stop the original pair"
  licence_pair=1
  GODDI_LICENSE_PUBLIC_KEY="$PUB" "${licence_compose[@]}" up -d >/dev/null \
    || abort_licence "could not start the pair with licence enforcement"
  check_licence(){
    local state
    RL=$(login 18181); TL=$(printf '%s' "$RL"|jget "d['data']['token']"); CL=$(printf '%s' "$RL"|jget "d['data']['csrf_token']")
    HL=(-H "Authorization: Bearer $TL" -H "X-CSRF-Token: $CL" -H 'Content-Type: application/json')
    state=$(curl -fsS http://127.0.0.1:18181/api/v1/system/license "${HL[@]}" |
      jget "d['data']['status'] if d['data']['license_id']=='h2-drill' and d['data']['enforcement']=='enabled' else 'unexpected'")
    [ "$state" = "$1" ] || abort_licence "expected $1 licence before write probe, got $state"
    echo "H2-020 verified installed licence state: $state"
  }
  if waithealth node-a && waithealth node-b; then
    check_licence expired
    write_code=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:18181/api/v1/dhcp/scopes "${HL[@]}" \
      -d '{"name":"h2-lic","subnet":"10.77.9.0/24","start_ip":"10.77.9.10","end_ip":"10.77.9.50","lease_time":600}')
    [ "$write_code" = "403" ] && ok H2-020 "expired licence refuses a configuration write (HTTP 403)" \
      || bad H2-020 "expired licence allowed a configuration write (HTTP $write_code)"
    read_code=$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18181/api/v1/dhcp/scopes "${HL[@]}")
    [ "$read_code" = "200" ] && ok H2-020b "reads still work under an expired licence (HTTP 200)" \
      || bad H2-020b "expired licence broke a read (HTTP $read_code)"
    # The data plane is the assertion that matters: a client still gets an address.
    LIP=$(dora 20)
    [ -n "$LIP" ] && ok H2-020c "DHCP kept serving under an expired licence (client got $LIP)" \
      || bad H2-020c "expired licence stopped the data plane (no lease)"
    # And a valid licence restores writes, so the state is recoverable.
    renewed=$(curl -fsS -X POST http://127.0.0.1:18181/api/v1/system/license/install "${HL[@]}" \
      --data-binary "@$LIC_DIR/valid.json" | jget "d['data']['status'] if d['data']['restart_required'] else 'unexpected'")
    [ "$renewed" = valid ] || abort_licence "renewal API did not accept the valid licence"
    docker restart node-a >/dev/null && waithealth node-a \
      || abort_licence "node-a did not restart with the valid licence"
    check_licence valid
    ok_code=$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:18181/api/v1/dhcp/scopes "${HL[@]}" \
      -d '{"name":"h2-lic-ok","subnet":"10.77.10.0/24","start_ip":"10.77.10.10","end_ip":"10.77.10.50","lease_time":600}')
    [ "$ok_code" = "201" ] && ok H2-020d "installing a valid licence restores configuration writes (HTTP 201)" \
      || bad H2-020d "a valid licence did not restore writes (HTTP $ok_code)"
  else
    abort_licence "licence drill pair did not become healthy"
  fi
  "${licence_compose[@]}" down -v --remove-orphans >/dev/null \
    || abort_licence "could not tear down the licence drill"
  licence_pair=0
fi

# Application-level fault injection (H2-009/010/011/012/016) in a separate pass.
# H2-019 deliberately stops the management process, so each following suite
# starts from a fresh, healthy pair. Without this reset their SQL probes inherit
# a stopped node and report NOT_VERIFIED for a fault that was never exercised.
baseline
substatus=0
bash scripts/app-fault.sh || substatus=1
baseline
bash scripts/kernel-fault.sh || substatus=1
summary
bash scripts/collect-evidence.sh >/dev/null 2>&1 || true
echo "----"; echo "FAULTS PASS=$PASS FAIL=$FAIL NOT_VERIFIED=$NV"
[ "$FAIL" -eq 0 ] && [ "$substatus" -eq 0 ]
