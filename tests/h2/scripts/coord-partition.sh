#!/usr/bin/env bash
# ADR-0005 coordinator partition drill.
#
# Three members: node-a and node-b are data nodes, node-c is a witness. The drill
# proves the properties the ADR requires and that a contract test cannot prove,
# because they depend on a real network:
#
#   1. A leader is elected over real HTTP and can publish configuration.
#   2. When the leader is cut off from the other two members it stops publishing
#      (a minority fails closed rather than serving on).
#   3. The majority side keeps working, so the cluster is not lost.
#
# Every check prints PASS/FAIL and appends a JSON line. A scenario that cannot be
# made to happen is NOT_VERIFIED, never PASS.
set -uo pipefail
cd "$(dirname "$0")/.."
TS=$(date -u +%Y%m%dT%H%M%SZ); OUT=reports; mkdir -p "$OUT"
J="$OUT/coord-partition-$TS.jsonl"; : > "$J"
PASS=0; FAIL=0; NV=0
record(){ # $1 id, $2 status, $3 detail
  printf '{"id":"%s","status":"%s","detail":"%s","ts":"%s"}\n' "$1" "$2" "${3//\"/\'}" "$TS" >> "$J"
}
ok(){ PASS=$((PASS+1)); record "$1" PASS "$2"; echo "PASS | $1 $2"; }
bad(){ FAIL=$((FAIL+1)); record "$1" FAIL "$2"; echo "FAIL | $1 $2"; }
nv(){ NV=$((NV+1)); record "$1" NOT_VERIFIED "$2"; echo "NOT_VERIFIED | $1 $2"; }

COMPOSE=(docker compose -f docker-compose.yml -f docker-compose.coord.yml)
waithealth(){ for _ in $(seq 1 60); do
    [ "$(docker inspect -f '{{.State.Health.Status}}' "$1" 2>/dev/null)" = healthy ] && return 0
    sleep 2
  done; return 1; }

# hostport maps a node to the host port its management API is published on.
hostport(){ case "$1" in node-a) echo 18181;; node-b) echo 18182;; *) echo "";; esac; }
login(){ # $1 port -> prints token
  local r t
  r=$(curl -s --max-time 5 -X POST "http://127.0.0.1:$1/api/v1/auth/login" -H 'Content-Type: application/json' \
    -d '{"username":"admin","password":"AdminPass-0123456789"}')
  t=$(printf '%s' "$r" | python3 -c 'import json,sys
try: d=json.load(sys.stdin)["data"]; print(d["token"]+"|"+d["csrf_token"])
except Exception: print("")')
  printf '%s' "$t"
}
# coord_role reads a node's role from its own status endpoint. Reading it from
# logs would make the drill depend on log formatting, and a role that can only be
# read out of a log line is one nobody can alert on either.
coord_role(){ # $1 port, $2 token
  curl -s --max-time 5 "http://127.0.0.1:$1/api/v1/cluster/coordinator" -H "Authorization: Bearer ${2%|*}" \
    | python3 -c 'import json,sys
try: print(json.load(sys.stdin)["data"]["role"])
except Exception: print("")'
}
# node_role logs in and reads the role, so callers do not repeat the dance.
node_role(){ # $1 node name
  local port tok
  port=$(hostport "$1"); [ -z "$port" ] && { echo ""; return; }
  tok=$(login "$port"); [ -z "$tok" ] && { echo ""; return; }
  coord_role "$port" "$tok"
}
# A scope create only exercises DHCP validation. Use the version service
# and echo the observed epoch, so the coordinator decides the write.
publish(){
  local epoch
  epoch=$(curl -fsS --max-time 5 "http://127.0.0.1:$1/api/v1/cluster/coordinator" -H "Authorization: Bearer ${2%|*}" |
    python3 -c 'import json,sys; print(int(json.load(sys.stdin)["data"]["epoch"]))') || return 1
  if [ "${4:-}" = stale ]; then epoch=$((epoch-1)); fi
  curl --max-time 10 -s -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$1/api/v1/config/publish" \
    -H "Authorization: Bearer ${2%|*}" -H "X-CSRF-Token: ${2#*|}" -H 'Content-Type: application/json' \
    -d "$(printf '{"resource_type":"dns_records","resource_id":"coord-zone","epoch":%s,"content":{"schema":1,"records":[{"name":"%s","type":"A","value":"192.0.2.1","ttl":300,"enabled":true}]}}' "$epoch" "$3")"
}

cleanup(){ "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1; }
trap cleanup EXIT
echo "### ADR-0005 coordinator partition drill"
"${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1
if ! "${COMPOSE[@]}" up -d >/dev/null 2>&1; then
  nv H2-021 "the three-member coordinator pair did not start"
  printf 'COORD PARTITION PASS=%d FAIL=%d NOT_VERIFIED=%d\n' "$PASS" "$FAIL" "$NV"
  exit 2
fi
if ! waithealth node-a || ! waithealth node-b || ! waithealth node-c; then
  nv H2-021 "the three-member coordinator pair did not become healthy"
  printf 'COORD PARTITION PASS=%d FAIL=%d NOT_VERIFIED=%d\n' "$PASS" "$FAIL" "$NV"
  exit 2
fi

# Isolated fixtures on both data nodes, before the first publish.
for node in node-a node-b; do
  docker exec "$node" sqlite3 /var/lib/goddi/goddi.db "INSERT INTO dns_zones
    (id,name,type,enabled,default_ttl,soa_mname,soa_rname,serial,refresh,retry,expire,minimum)
    VALUES ('coord-zone','coord.test.','primary',1,3600,'ns.coord.test.','hostmaster.coord.test.',1,3600,600,86400,300);" ||
    { bad H2-021 "failed to seed test zone"; exit 1; }
done

# 1. A leader is elected. With three members and one heartbeat per second, one of
#    the two data nodes must win within the election timeout plus a margin.
leader=""
for _ in $(seq 1 20); do
  for n in node-a node-b; do
    if [ "$(node_role "$n")" = "leader" ]; then leader=$n; break; fi
  done
  [ -n "$leader" ] && break
  sleep 1
done
if [ -n "$leader" ]; then
  ok H2-021 "a leader was elected over the peer channel ($leader)"
else
  bad H2-021 "no leader was elected in a healthy three-member cluster"
fi

# 2. The leader can publish.
if [ -n "$leader" ]; then
  port=$(hostport "$leader")
  tok=$(login "$port")
  if [ -n "$tok" ]; then
    stale=$(publish "$port" "$tok" "coord-stale-$TS" stale)
    [ "$stale" = 403 ] && ok H2-021g "leader rejected stale epoch (HTTP 403)" ||
      bad H2-021g "stale epoch returned HTTP $stale"
    code=$(publish "$port" "$tok" "coord-ok-$TS")
    [ "$code" = "201" ] && ok H2-021b "the elected leader publishes configuration (HTTP 201)" \
      || bad H2-021b "the elected leader could not publish (HTTP $code)"
  else
    nv H2-021b "could not log in to the leader"
  fi
fi

# 3. Partition the leader from the other two. The leader loses its majority and
#    must stop publishing; the surviving side must keep a leader.
if [ -n "$leader" ]; then
  other=node-a; [ "$leader" = "node-a" ] && other=node-b
  # Preserve host access for observation. Block all addresses Docker DNS
  # can return for either peer, including shared client and replica networks.
  for peer in "$other" node-c; do
    ips=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$peer")
    [ -n "$ips" ] || { nv H2-021c "missing peer addresses"; exit 2; }
    for ip in $ips; do
      docker exec "$leader" ip route add blackhole "$ip/32" || { nv H2-021c "isolation failed"; exit 2; }
    done
  done
  sleep 10
  lport=$(hostport "$leader"); ltok=$(login "$lport"); role=$(coord_role "$lport" "$ltok")
  if [[ "$role" != follower && "$role" != candidate && "$role" != fenced && "$role" != leader ]]; then
    bad H2-021c "no role returned by the isolated leader"
  elif [ "$role" = "leader" ]; then
    bad H2-021c "the isolated leader still believes it leads (role=$role)"
  else
    ok H2-021c "the isolated leader stepped down (role=$role)"
  fi
  port=$(hostport "$leader")
  tok=$(login "$port")
  if [ -n "$tok" ]; then
    code=$(publish "$port" "$tok" "coord-minority-$TS")
    [ "$code" = "403" ] && ok H2-021d "the minority side refuses a configuration write (HTTP 403)" \
      || bad H2-021d "the minority side accepted or errored a write (HTTP $code)"
  else
    nv H2-021d "could not log in to the isolated leader"
  fi
  # The majority side must still have a leader, or the cluster is lost.
  mleader=""
  for _ in $(seq 1 15); do
    if [ "$(node_role "$other")" = "leader" ]; then mleader=$other; break; fi
    sleep 1
  done
  if [ -n "$mleader" ]; then
    ok H2-021e "the majority side elected a leader ($mleader)"
    oport=$(hostport "$other")
    otok=$(login "$oport")
    if [ -n "$otok" ]; then
      ocode=$(publish "$oport" "$otok" "coord-majority-$TS")
      [ "$ocode" = "201" ] && ok H2-021f "the majority side publishes configuration (HTTP 201)" \
        || bad H2-021f "the majority side could not publish (HTTP $ocode)"
    else
      nv H2-021f "could not log in to the majority leader"
    fi
  else
    bad H2-021e "the majority side did not elect a leader"
  fi
else
  nv H2-021c "no leader to isolate"
  nv H2-021d "no leader to isolate"
  nv H2-021e "no leader to isolate"
  nv H2-021f "no leader to isolate"
fi

printf 'COORD PARTITION PASS=%d FAIL=%d NOT_VERIFIED=%d\n' "$PASS" "$FAIL" "$NV"
python3 - "$J" "$OUT/coord-partition-summary-$TS.json" "$PASS" "$FAIL" "$NV" <<'PY'
import json, sys
src, dst, p, f, nv = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4]), int(sys.argv[5])
rows = [json.loads(l) for l in open(src) if l.strip()]
json.dump({"suite": "coord-partition", "timestamp": __import__("re").search(r"(\d{8}T\d{6}Z)", src).group(1),
           "pass": p, "fail": f, "not_verified": nv, "checks": rows}, open(dst, "w"), indent=2, sort_keys=True)
PY
[ "$FAIL" -eq 0 ] && [ "$NV" -eq 0 ]
