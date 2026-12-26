#!/usr/bin/env bash
# Application-level fault injection (H2-009/010/011/012/016). These do not need
# tc/netem or extra capabilities: they tamper with the durable state the product
# itself reads, and then check that the product fails closed instead of
# silently serving wrong data. Every tamper is undone in a trap.
set -uo pipefail
cd "$(dirname "$0")/.."
TS=$(date -u +%Y%m%dT%H%M%SZ); OUT=reports; mkdir -p "$OUT"
J="$OUT/app-faults-$TS.jsonl"; : > "$J"
PASS=0; FAIL=0; NV=0
rec(){ printf '{"id":"%s","verdict":"%s","detail":"%s"}\n' "$1" "$2" "${3//\"/\'}" >> "$J"; }
ok(){ echo "PASS | $1 $2"; PASS=$((PASS+1)); rec "$1" PASS "$2"; }
bad(){ echo "FAIL | $1 $2"; FAIL=$((FAIL+1)); rec "$1" FAIL "$2"; }
nv(){ echo "NOT_VERIFIED | $1 $2"; NV=$((NV+1)); rec "$1" NOT_VERIFIED "$2"; }
jget(){ python3 -c "import sys,json;d=json.load(sys.stdin);print($1)" 2>/dev/null; }
login(){ curl -s -X POST "http://127.0.0.1:$1/api/v1/auth/login" -H 'Content-Type: application/json' -d '{"username":"admin","password":"AdminPass-0123456789"}'; }
RA=$(login 18181); TOK=$(printf '%s' "$RA"|jget "d['data']['token']"); CS=$(printf '%s' "$RA"|jget "d['data']['csrf_token']")
H=(-H "Authorization: Bearer $TOK" -H "X-CSRF-Token: $CS" -H 'Content-Type: application/json')
sq(){ docker exec node-a sh -c "sqlite3 -noheader $1 \"$2\"" 2>/dev/null | tr -d '\r'; }
# The same query against the volume, for when the node has exited (a fail-closed
# startup leaves nothing to exec into).
sqvol(){ docker run --rm --entrypoint sh -v goddi-h2_node-a-data:/d goddi:h2 -c "sqlite3 -noheader /d/$1 \"$2\"" 2>/dev/null | tr -d '\r'; }
# Restore every tamper even if the script is interrupted: a half-restored H2 pair
# would make later suites fail for the wrong reason.
TAMPERED_LEASE=""; TAMPERED_ORIG=""
cleanup(){ CLIENT_IP=$(bash scripts/client-fixture-ip.sh); docker exec client sh -c "ip link set eth0 down 2>/dev/null; ip addr flush dev eth0 2>/dev/null; ip link set eth0 address 02:00:00:00:00:aa; ip link set eth0 up; ip addr add $CLIENT_IP/24 dev eth0 2>/dev/null; ip route add default via 10.77.3.1 2>/dev/null; true" >/dev/null 2>&1
  if [[ "${original:-}" =~ ^[0-9]+$ ]]; then
    sq /var/lib/goddi/goddi.db "update facts_projection_watermark set applied_seq=$original where domain='ipam';" >/dev/null
  fi
  sq /var/lib/goddi/leases.db "drop trigger if exists h2_block_write;" >/dev/null
  sq /var/lib/goddi/goddi.db "drop trigger if exists h2_pause_consumer;" >/dev/null
  if [ -n "${TAMPERED_LEASE:-}" ]; then
    sqvol leases.db "update dhcp_leases set ip_address='$TAMPERED_ORIG' where ip_address='203.0.113.250';" >/dev/null 2>&1
    docker start node-a >/dev/null 2>&1
  fi
}
trap cleanup EXIT
dora(){ docker exec client sh -c "ip link set eth0 down; ip link set eth0 address 02:00:00:00:03:$1; ip link set eth0 up; rm -f /tmp/af.log; udhcpc -i eth0 -n -q -f -x hostname:af$1 -t 5 -T 2 >/tmp/af.log 2>&1; grep -o 'lease of [0-9.]*' /tmp/af.log | awk '{print \$3}' | head -1"; }

# Facts are only produced when the binding's address resolves to an IPAM space,
# so the fixture needs a space+subnet covering the scope before any DORA. Without
# it the producer outbox stays empty and the facts-fault scenarios have nothing
# to exercise.
SP=$(curl -s http://127.0.0.1:18181/api/v1/ipam/spaces -H "Authorization: Bearer $TOK" \
  | python3 -c "import sys,json;d=json.load(sys.stdin)['data'];print(next((x['id'] for x in d if x['name']=='h2-space'),''))")
if [ -z "${SP:-}" ]; then
  SP=$(curl -s -X POST http://127.0.0.1:18181/api/v1/ipam/spaces "${H[@]}" -d '{"name":"h2-space","description":"h2 app-fault"}' | jget "d['data']['id']")
fi
if [ -n "${SP:-}" ]; then
  HAS=$(curl -s "http://127.0.0.1:18181/api/v1/ipam/subnets?space_id=$SP" -H "Authorization: Bearer $TOK" \
    | python3 -c "import sys,json;d=json.load(sys.stdin)['data'];print(next((x['id'] for x in d if x['cidr']=='10.77.3.0/24'),''))")
  [ -z "${HAS:-}" ] && curl -s -X POST http://127.0.0.1:18181/api/v1/ipam/subnets "${H[@]}" \
    -d "{\"space_id\":\"$SP\",\"name\":\"h2-subnet\",\"cidr\":\"10.77.3.0/24\",\"vlan_id\":130}" -o /dev/null
  sleep 5   # let the subnet reach the lease plane before the first binding
fi

# make sure the fixture scope exists
curl -s -X POST http://127.0.0.1:18181/api/v1/dhcp/scopes "${H[@]}" \
  -d '{"name":"h2-appfault","subnet":"10.77.3.0/24","start_ip":"10.77.3.100","end_ip":"10.77.3.240","lease_time":600}' -o /dev/null
sleep 4

echo "### H2-009 duplicate / re-delivered replication event"
# Exercise delivery deduplication at the producer. Rewinding only the
# consumer status would instead break the already-advanced hash chain.
control(){ sq /var/lib/goddi/goddi.db "$1"; }
leases(){ sq /var/lib/goddi/leases.db "$1"; }
restart_owner(){
  docker restart node-a >/dev/null 2>&1
  for _ in $(seq 1 40); do
    [ "$(docker inspect -f '{{.State.Health.Status}}' node-a 2>/dev/null)" = healthy ] && break
    sleep 2
  done
  sleep 5
}
IP=$(dora 01)
if [ -n "$IP" ]; then
  for _ in $(seq 1 30); do
    ev=$(control "select event_id from dhcp_ipam_observation_events where status='done' and json_extract(payload,'$.ip')='$IP' order by sequence desc limit 1;")
    [ -n "$ev" ] && break
    sleep 1
  done
  projection="select * from ipam_addresses where ip_address='$IP';"
  before=$(control "$projection")
  if [ -n "$before" ] && [ -n "$ev" ] && leases "insert into dhcp_ipam_observation_event_dirty(event_id) values('$ev');"; then
    for _ in $(seq 1 30); do
      queued=$(leases "select count(*) from dhcp_ipam_observation_event_dirty where event_id='$ev';")
      relayed=$(control "select count(*) from facts_projection_watermark w join dhcp_ipam_observation_events e on e.sequence<=w.applied_seq where w.domain='facts_relay' and e.event_id='$ev';")
      [ "$queued" = 0 ] && [ "$relayed" = 1 ] && break
      sleep 1
    done
    st=$(control "select status from dhcp_ipam_observation_events where event_id='$ev';")
    if [ "$queued" = 0 ] && [ "$relayed" = 1 ] && [ "$st" = done ] && [ "$before" = "$(control "$projection")" ]; then
      ok H2-009 "producer replay drained with identical IPAM projection and event status done"
    else bad H2-009 "replay queue=$queued, relayed=$relayed, status=$st or projection changed"; fi
  else bad H2-009 "could not requeue the consumed event for $IP"; fi
else nv H2-009 "no lease available for the re-delivery test"; fi

echo "### H2-010 lease log / hash tamper"
# Corrupt a lease row's address so it no longer belongs to its scope pool, then
# restart: the WAL store must refuse to publish an invalid snapshot rather than
# serve it.
IP2=$(dora 02)
if [ -n "${IP2:-}" ]; then
  sleep 3
  orig=$(sq /var/lib/goddi/leases.db "select ip_address from dhcp_leases where ip_address='$IP2' limit 1;")
  TAMPERED_LEASE="$IP2"; TAMPERED_ORIG="$orig"
  sq /var/lib/goddi/leases.db "update dhcp_leases set ip_address='203.0.113.250' where ip_address='$IP2';" >/dev/null
  docker restart node-a >/dev/null 2>&1
  for _ in $(seq 1 30); do
    [ "$(docker inspect -f '{{.State.Status}}' node-a 2>/dev/null)" = exited ] && break
    sleep 2
  done
  sleep 3
  logs=$(docker logs --since 120s node-a 2>&1)
  if [ "$(docker inspect -f '{{.State.Status}}' node-a)" = exited ]; then
  case "$logs" in
    *"outside scope"*|*"publish snapshot"*|*"invalid"*)
      ok H2-010 "invalid lease snapshot refused at startup (node exited rather than serving it)";;
    *) if [ "$(docker inspect -f '{{.State.Health.Status}}' node-a 2>/dev/null)" = healthy ]; then
         nv H2-010 "startup tolerated the tampered row without a logged refusal"
       else bad H2-010 "node unhealthy after tamper without a classified refusal"; fi;;
  esac
  else bad H2-010 "tampered snapshot did not stop the node"; docker stop node-a >/dev/null; fi
  # The node exited (that is the point), so the repair runs against the volume.
  sqvol leases.db "update dhcp_leases set ip_address='$TAMPERED_ORIG' where ip_address='203.0.113.250';" >/dev/null 2>&1
  TAMPERED_LEASE=""
  docker start node-a >/dev/null 2>&1
  for _ in $(seq 1 40); do [ "$(docker inspect -f '{{.State.Health.Status}}' node-a 2>/dev/null)" = healthy ] && break; sleep 2; done
else nv H2-010 "no lease available for the tamper test"; fi

echo "### H2-011 facts watermark ahead of reality"
# A scope/subnet projection gauge cannot detect an invalid event sequence.
original=$(control "select applied_seq from facts_projection_watermark where domain='ipam';")
if [[ "$original" =~ ^[0-9]+$ ]] && control "update facts_projection_watermark set applied_seq=(select max(sequence)+50 from dhcp_ipam_observation_events) where domain='ipam';"; then
  for _ in $(seq 1 20); do
    gaps=$(curl -s -H "Authorization: Bearer $TOK" http://127.0.0.1:18181/metrics | awk '/^goddi_facts_consumer_gap[{]domain="ipam"[}]/ {print $2}')
    [ "$gaps" = 1 ] && break
    sleep 2
  done
  control "update facts_projection_watermark set applied_seq=$original where domain='ipam';" && original="" || bad H2-011 "restore failed"
  if [ "$gaps" = 1 ]; then ok H2-011 "IPAM consumer gap gauge reached 1"
  elif [ -z "$gaps" ]; then nv H2-011 "IPAM consumer gap gauge unavailable"
  else bad H2-011 "IPAM consumer gap gauge stayed at $gaps"; fi
else nv H2-011 "could not inject watermark"; fi

echo "### H2-012 SQLite write fault"
# chmod cannot revoke an already open SQLite descriptor.
before=$(leases "select count(*) from dhcp_leases;")
if leases "create trigger h2_block_write before insert on dhcp_leases begin select raise(abort,'H2_WRITE_BLOCK'); end;"; then
  blocked=$(dora 03)
  after=$(leases "select count(*) from dhcp_leases;")
  leases "drop trigger h2_block_write;"
  # In this WAL fixture SQLite is a projection. An ACK is allowed only
  # if the durable binding survives and reaches SQLite after recovery.
  # AsyncApplier latches write failures. Remove the fault and restart
  # explicitly to rebuild the projection from the durable WAL.
  restart_owner
  recovered=$(dora 03)
  for _ in $(seq 1 20); do
    projected=$(leases "select count(*) from dhcp_leases where ip_address='$recovered' and lower(mac_address)='02:00:00:00:03:03';")
    [ "$projected" = 1 ] && break
    sleep 1
  done
  if [ -z "$before" ] || [ "$before" != "$after" ]; then bad H2-012 "lease count changed during blocked insert"
  elif [ -n "$blocked" ] && [ "$blocked" != "$recovered" ]; then bad H2-012 "lost WAL binding $blocked after projection fault"
  elif [ -n "$recovered" ] && [ "$projected" = 1 ]; then ok H2-012 "SQLite insert blocked, ACK=${blocked:-none}, after restart retry and projection agree on $recovered"
  else bad H2-012 "could not confirm projection recovery"; fi
else nv H2-012 "could not inject SQLite insert fault"; fi

echo "### H2-016 IPAM consumer fault and recovery"
if control "create trigger h2_pause_consumer before update of status on dhcp_ipam_observation_events when new.status='done' begin select raise(abort,'H2_PAUSE'); end;"; then
  IP4=$(dora 04)
  for _ in $(seq 1 20); do
    ev=$(control "select event_id from dhcp_ipam_observation_events where status='pending' and json_extract(payload,'$.ip')='$IP4' limit 1;")
    [ -n "$ev" ] && break
    sleep 1
  done
  control "drop trigger h2_pause_consumer;"
  if [ -n "$ev" ] && [ -n "$IP4" ]; then
    # A failed consumer cannot be reused. Restart to replay the durable queue.
    restart_owner
    for _ in $(seq 1 30); do
      st=$(control "select status from dhcp_ipam_observation_events where event_id='$ev';")
      [ "$st" = done ] && break
      sleep 1
    done
    if [ "$st" = done ] && [ "$(control "select count(*) from dhcp_ipam_observation_events where status!='done';")" = 0 ] && [ "$(control "select count(*) from ipam_addresses where ip_address='$IP4';")" = 1 ]; then
      ok H2-016 "after restart backlog drained, blocked event recovered from pending to done and projected $IP4 once"
    else bad H2-016 "event did not recover, status=$st"; fi
  else nv H2-016 "no pending event observed"; fi
else nv H2-016 "could not inject consumer fault"; fi

printf '{"suite":"app-faults","timestamp":"%s","pass":%d,"fail":%d,"not_verified":%d}\n' "$TS" "$PASS" "$FAIL" "$NV" > "$OUT/app-faults-summary-$TS.json"
echo "----"; echo "APP-FAULTS PASS=$PASS FAIL=$FAIL NOT_VERIFIED=$NV"
[ "$FAIL" -eq 0 ]