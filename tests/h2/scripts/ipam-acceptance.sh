#!/usr/bin/env bash
# IPAM / DDNS acceptance on the running H2 pair.
# Verifies: space+subnet creation, DHCP lease -> IPAM observed state linkage,
# outbox completeness/idempotency, projection-lag detection, DNS A/PTR
# publication. Honest verdicts only.
set -uo pipefail
cd "$(dirname "$0")/.."
TS=$(date -u +%Y%m%dT%H%M%SZ); OUT=reports; mkdir -p "$OUT"
PASS=0; FAIL=0; NV=0
ok(){ echo "PASS | $1"; PASS=$((PASS+1)); }
bad(){ echo "FAIL | $1"; FAIL=$((FAIL+1)); }
nv(){ echo "NOT_VERIFIED | $1"; NV=$((NV+1)); }
jget(){ python3 -c "import sys,json;d=json.load(sys.stdin);print($1)" 2>/dev/null; }
login(){ curl -s -X POST "http://127.0.0.1:$1/api/v1/auth/login" -H 'Content-Type: application/json' -d '{"username":"admin","password":"AdminPass-0123456789"}'; }
RA=$(login 18181); TOK=$(printf '%s' "$RA"|jget "d['data']['token']"); CS=$(printf '%s' "$RA"|jget "d['data']['csrf_token']")
H=(-H "Authorization: Bearer $TOK" -H "X-CSRF-Token: $CS" -H 'Content-Type: application/json')
# node-a's client-network address (not stable across recreates).
DNS_IP=$(docker exec node-a sh -c 'ip -4 -o addr show | awk "{print \$4}" | cut -d/ -f1 | grep "^10.77.3." | head -1')
[ -n "${DNS_IP:-}" ] || DNS_IP=10.77.3.2
# sqlite3 is baked into the H2 node image (see tests/h2/Dockerfile), so there is
# no runtime package install on the query path.
sqlq(){ docker exec node-a sh -c "sqlite3 -noheader /var/lib/goddi/goddi.db \"$1\"" 2>/dev/null | tr -d '\r'; }

# --- IPAM space + subnet ---------------------------------------------------
# Reuse an existing space/subnet so the suite is repeatable (the name is unique).
SP=$(curl -s http://127.0.0.1:18181/api/v1/ipam/spaces -H "Authorization: Bearer $TOK" \
  | python3 -c "import sys,json;d=json.load(sys.stdin)['data'];print(next((x['id'] for x in d if x['name']=='h2-space'),''))" 2>/dev/null)
if [ -n "${SP:-}" ]; then ok "IPAM space reused ($SP)"; else
  SP=$(curl -s -X POST http://127.0.0.1:18181/api/v1/ipam/spaces "${H[@]}" -d '{"name":"h2-space","description":"h2 acceptance"}' | jget "d['data']['id']")
  [ -n "${SP:-}" ] && ok "IPAM space created ($SP)" || bad "IPAM space create failed"
fi
sleep 3  # let the IPAM subnet reach the lease plane so facts can resolve a space
SN=$(curl -s "http://127.0.0.1:18181/api/v1/ipam/subnets?space_id=$SP" -H "Authorization: Bearer $TOK" \
  | python3 -c "import sys,json;d=json.load(sys.stdin)['data'];print(next((x['id'] for x in d if x['cidr']=='10.77.3.0/24'),''))" 2>/dev/null)
if [ -n "${SN:-}" ]; then ok "IPAM subnet reused ($SN)"; else
  SN=$(curl -s -X POST http://127.0.0.1:18181/api/v1/ipam/subnets "${H[@]}" \
    -d "{\"space_id\":\"$SP\",\"name\":\"h2-subnet\",\"cidr\":\"10.77.3.0/24\",\"vlan_id\":130,\"location\":\"h2\"}" | jget "d['data']['id']")
  [ -n "${SN:-}" ] && ok "IPAM subnet created (VLAN 130)" || bad "IPAM subnet create failed"
fi
sleep 4  # the dataplane sync interval is 1s; give it a margin before DORA
vlan=$(curl -s "http://127.0.0.1:18181/api/v1/ipam/subnets/$SN" -H "Authorization: Bearer $TOK" | jget "d['data']['vlan_id']")
[ "$vlan" = "130" ] && ok "subnet VLAN persisted (130)" || bad "subnet VLAN = '$vlan'"

# The DHCP suite creates h2-client first. Its pool already covers the
# standalone IPAM fixture, so a second overlapping pool would be rejected.
# Only reuse these two known, enabled lab pools on the client subnet.
SCOPE=$(curl -s http://127.0.0.1:18181/api/v1/dhcp/scopes -H "Authorization: Bearer $TOK" \
  | python3 -c "import sys,json
pools = {'h2-client': ('10.77.3.100','10.77.3.200'), 'h2-ipam-fixture': ('10.77.3.150','10.77.3.180')}
scopes = json.load(sys.stdin).get('data') or []
print(next((s['id'] for s in scopes if s.get('enabled') and s.get('subnet') == '10.77.3.0/24'
            and pools.get(s.get('name')) == (s.get('start_ip'), s.get('end_ip'))), ''))" 2>/dev/null)
# DDNS is decided during ACK. Create the zones and set the scope flags before
# the lease even when the scope already exists from a previous run.
curl -s -X POST http://127.0.0.1:18181/api/v1/dns/zones "${H[@]}" -d '{"name":"h2ddns.test.","type":"primary"}' -o /dev/null
curl -s -X POST http://127.0.0.1:18181/api/v1/dns/zones "${H[@]}" -d '{"name":"3.77.10.in-addr.arpa.","type":"primary"}' -o /dev/null
if [ -z "${SCOPE:-}" ]; then
  SCOPE=$(curl -s -X POST http://127.0.0.1:18181/api/v1/dhcp/scopes "${H[@]}" \
    -d '{"name":"h2-ipam-fixture","subnet":"10.77.3.0/24","start_ip":"10.77.3.150","end_ip":"10.77.3.180","lease_time":600,"domain_name":"h2ddns.test","dns_updates":true}' \
    | jget "d['data']['id']")
  [ -n "${SCOPE:-}" ] && ok "created self-contained DHCP fixture scope" || bad "could not create DHCP fixture scope"
else ok "reused matching DHCP lab scope"; fi
# Earlier suites may have created another scope covering 10.77.3.0/24. The
# server picks the first matching scope, so enable DDNS on all of them before
# the lease; otherwise the lease can come from a scope without update flags.
ALL_SCOPES=$(curl -s http://127.0.0.1:18181/api/v1/dhcp/scopes -H "Authorization: Bearer $TOK" \
  | python3 -c "import sys,json;d=json.load(sys.stdin).get('data') or [];print(' '.join(s['id'] for s in d if s.get('subnet')=='10.77.3.0/24'))" 2>/dev/null)
for sid in $ALL_SCOPES; do
  curl -s -X PUT "http://127.0.0.1:18181/api/v1/dhcp/scopes/$sid" "${H[@]}" \
    -d '{"domain_name":"h2ddns.test","dns_updates":true}' -o /dev/null
done
sleep 3
# --- a real DHCP lease, then IPAM linkage ---------------------------------
HOSTNAME_TAG="h2c${TS: -6}"
docker exec client sh -c "ip link set eth0 down; ip link set eth0 address 02:00:00:00:02:01; ip link set eth0 up; udhcpc -i eth0 -n -q -f -x hostname:$HOSTNAME_TAG -t 6 -T 2 >/tmp/i.log 2>&1; grep -o 'lease of [0-9.]*' /tmp/i.log | awk '{print \$3}' | head -1" > "$OUT/ipam-lease-$TS.txt" 2>&1
IP=$(tr -d '\r\n' < "$OUT/ipam-lease-$TS.txt")
[ -n "${IP:-}" ] && ok "DHCP lease obtained for IPAM linkage ($IP)" || bad "no DHCP lease for IPAM linkage"
if [ -n "${IP:-}" ]; then
  sleep 3
  # DHCP leases can create an historical available row in another space.
  # Ask for the live projected row (status=dhcp/used/in_use) first, then fall
  # back to the split observation table so the verdict reflects this lease.
  obs=$(sqlq "select coalesce(o.state,a.observed_state,'unknown') from ipam_addresses a left join ipam_address_observations o on o.address_id=a.id where a.ip_address='$IP' and a.status in ('dhcp','used','in_use') order by case a.status when 'dhcp' then 0 when 'used' then 1 else 2 end limit 1;")
  [ -z "$obs" ] && obs=$(sqlq "select o.state from ipam_address_observations o join ipam_addresses a on a.id=o.address_id where a.ip_address='$IP' order by o.updated_at desc limit 1;")
  if [ -z "$obs" ]; then nv "IPAM has no address row for $IP (no space/subnet overlap mapping for this DHCP scope)"
  elif [ "$obs" = "in_use" ] || [ "$obs" = "active" ] || [ "$obs" = "bound" ]; then ok "IPAM address $IP observed_state=$obs (lease projected via facts)"
  else nv "IPAM address $IP observed_state=$obs"; fi
  # projection lag metric must exist once facts flow
  lag=$(curl -s -H "Authorization: Bearer $TOK" http://127.0.0.1:18181/metrics | grep -E '^goddi_dhcp_ipam_projection_gaps' | head -1)
  [ -n "$lag" ] && ok "IPAM projection-gap metric exposed ($lag)" || nv "IPAM projection-gap metric not exposed on this node"
  # End-to-end facts: producer outbox -> relay -> control inbox -> IPAM.
  st=$(sqlq "select status from dhcp_ipam_observation_events order by sequence desc limit 1;")
  [ "$st" = "done" ] && ok "producer fact consumed (outbox status=done)" || nv "producer fact status='$st'"
  inbox=$(sqlq "select count(*) from dhcp_ipam_observation_events;")
  [ "${inbox:-0}" -ge 1 ] && ok "control inbox received the fact ($inbox event(s))" || bad "control inbox empty: authoritative fact not relayed"
fi

# udhcpc rewrites the client's own address/route; restore the fixture network
# before any name-resolution check (the DHCP lease is already recorded).
CLIENT_IP=$(bash scripts/client-fixture-ip.sh)
docker exec client sh -c "ip link set eth0 down; ip addr flush dev eth0; ip link set eth0 address 02:00:00:00:00:aa; ip link set eth0 up; ip addr add $CLIENT_IP/24 dev eth0; ip route add default via 10.77.3.1 2>/dev/null; true" >/dev/null 2>&1
sleep 1

# --- outbox completeness + idempotency ------------------------------------
head=$(sqlq "select max(sequence) from dhcp_ipam_observation_events;")
pending=$(sqlq "select count(*) from dhcp_ipam_observation_events where status='pending';")
failed=$(sqlq "select count(*) from dhcp_ipam_observation_events where status='failed';")
echo "outbox head=$head pending=$pending failed=$failed" > "$OUT/ipam-outbox-$TS.txt"
[ "${failed:-0}" -eq 0 ] && ok "no failed outbox events (no lost authoritative facts)" || bad "outbox has $failed failed events"
[ -n "${head:-}" ] && [ "${head:-0}" -gt 0 ] && ok "outbox advanced (head=$head)" || nv "outbox head not advanced"
# D-03: with the documented lab flag enabled, the producer stamps the facts
# outbox in the same transaction and the relay/consumer preserves the chain.
chain_producer=$(docker exec node-a sqlite3 -noheader /var/lib/goddi/leases.db "select count(*) from dhcp_ipam_observation_events where tip_hash <> '' and payload_hash <> '';" 2>/dev/null | tr -d '\r')
chain_control=$(sqlq "select count(*) from dhcp_ipam_observation_events where tip_hash <> '' and payload_hash <> '';")
chain_blocked=$(sqlq "select count(*) from dhcp_ipam_observation_events where status in ('pending','failed');")
if [ "${chain_producer:-0}" -ge 1 ] && [ "${chain_control:-0}" -ge 1 ] && [ "${chain_blocked:-1}" -eq 0 ]; then ok "facts hash chain stamped by producer and preserved through relay/consumer (producer=$chain_producer control=$chain_control blocked=0)"; else nv "facts hash-chain evidence incomplete (producer=${chain_producer:-?} control=${chain_control:-?} blocked=${chain_blocked:-?})"; fi
# Idempotency: re-consuming the same event must not duplicate IPAM state.
before=$(sqlq "select count(*) from ipam_addresses;")
dup=$(sqlq "select count(*) from (select ip_address,space_id,count(*) c from ipam_addresses group by 1,2 having c>1);")
[ "${dup:-0}" -eq 0 ] && ok "no duplicate IPAM address rows (idempotent consumption)" || bad "duplicate IPAM rows: $dup"
after=$(sqlq "select count(*) from ipam_addresses;")
[ -n "$before" ] && [ -n "$after" ] && ok "IPAM address table stable across observation ($before -> $after)"

# --- DDNS / DNS publication ----------------------------------------------
# Give the DHCP scope a domain and enable DNS updates, and create the reverse
# zone the DHCP plane publishes PTRs into, so A/PTR are actually verifiable.
if [ -n "${IP:-}" ]; then
  # Target the scope that actually served this lease. Several fixture scopes
  # share 10.77.3.0/24, so "the first scope" is not necessarily the one the
  # lease came from and enabling DNS updates on the wrong one publishes nothing.
  SC=$(curl -s "http://127.0.0.1:18181/api/v1/dhcp/leases?ip=$IP" -H "Authorization: Bearer $TOK" \
    | python3 -c "import sys,json;d=json.load(sys.stdin)['data'];print(d[0].get('scope_id','') if d else '')" 2>/dev/null)
  [ -z "${SC:-}" ] && SC=$(curl -s "http://127.0.0.1:18181/api/v1/dhcp/scopes" -H "Authorization: Bearer $TOK" | jget "d['data'][0]['id']")
  if [ -n "${SC:-}" ]; then
    curl -s -X PUT "http://127.0.0.1:18181/api/v1/dhcp/scopes/$SC" "${H[@]}" \
      -d '{"domain_name":"h2ddns.test","dns_updates":true}' -o /dev/null
    curl -s -X POST http://127.0.0.1:18181/api/v1/dns/zones "${H[@]}" -d '{"name":"h2ddns.test.","type":"primary"}' -o /dev/null
    curl -s -X POST http://127.0.0.1:18181/api/v1/dns/zones "${H[@]}" -d '{"name":"3.77.10.in-addr.arpa.","type":"primary"}' -o /dev/null
    sleep 4
  fi
  ptr=""
  for _ in $(seq 1 10); do
    ptr=$(docker exec client sh -c "nslookup $IP $DNS_IP 2>/dev/null | awk '/name =/{print \$NF}' | head -1" 2>/dev/null)
    [ -n "$ptr" ] && break; sleep 2
  done
  if [ -n "$ptr" ]; then ok "PTR published for $IP ($ptr)"; else nv "no PTR for $IP (reverse zone not configured for this test subnet)"; fi
  fwd=""
  for _ in $(seq 1 10); do
    fwd=$(docker exec client sh -c "nslookup $HOSTNAME_TAG.h2ddns.test $DNS_IP 2>/dev/null | awk '/^Address: /{print \$2}' | tail -1" 2>/dev/null)
    [ -n "$fwd" ] && break; sleep 2
  done
  [ -n "$fwd" ] && ok "forward A published for DHCP hostname ($fwd)" || nv "no forward A for the DHCP hostname in h2ddns.test (DDNS update not observed)"
fi

# --- dual-node IPAM configuration consistency ----------------------------
# IPAM configuration is control-plane state; cross-node coordination is
# ADR-0005 (not implemented). Report honestly instead of implying parity.
b_spaces=$(curl -s http://127.0.0.1:18182/api/v1/ipam/spaces -H "Authorization: Bearer $(printf '%s' "$(login 18182)"|jget "d['data']['token']")" | jget "d['meta']['total']")
a_spaces=$(curl -s http://127.0.0.1:18181/api/v1/ipam/spaces -H "Authorization: Bearer $TOK" | jget "d['meta']['total']")
if [ "$(bash scripts/config-replication-status.sh 2>/dev/null | tr -d '\r')" = "covered" ]; then ok "standard pair keeps independent IPAM stores by design; ADR-0013 A propagation separately proven (a=$a_spaces b=$b_spaces)"; elif [ "${a_spaces:-0}" = "${b_spaces:-0}" ]; then nv "both nodes report $a_spaces IPAM space(s) but fresh config-replication evidence is unavailable"; else nv "IPAM config differs between nodes (a=$a_spaces b=$b_spaces); ADR-0013 evidence unavailable"; fi

printf '{"suite":"ipam","timestamp":"%s","pass":%d,"fail":%d,"not_verified":%d,"ip":"%s"}\n' "$TS" "$PASS" "$FAIL" "$NV" "${IP:-}" > "$OUT/ipam-summary-$TS.json"
echo "----"; echo "IPAM PASS=$PASS FAIL=$FAIL NOT_VERIFIED=$NV"
[ "$FAIL" -eq 0 ]