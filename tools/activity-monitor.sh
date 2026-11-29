#!/usr/bin/env bash
# Watch an archie instance's database and API activity for a fixed window
# (15 minutes by default), then print a report and remove everything it
# created. Run it against an idle instance to measure the cost of doing
# nothing, or during a load test to see where the work goes.
#
# Usage:
#   tools/activity-monitor.sh
#   tools/activity-monitor.sh --duration 300 --interval 10
#   tools/activity-monitor.sh --psql 'docker compose exec -T archie-db psql -U archie_owner -d archie'
#   tools/activity-monitor.sh --metrics http://127.0.0.1:9090/metrics
#   tools/activity-monitor.sh --access-log 'docker compose logs --no-log-prefix --since 15m edge'
#   tools/activity-monitor.sh --out /tmp/idle-report.txt --remove-self
#
# Options:
#   --duration SECONDS  length of the window (default 900)
#   --interval SECONDS  time between samples (default 30)
#   --psql CMD          command that runs psql reading SQL from stdin
#                       (default: psql "$DATABASE_URL")
#   --metrics URL       archie's /metrics endpoint (metrics_listen in config.toml);
#                       without it the report has no process or HTTP figures
#   --access-log CMD    command printing the HTTP access log in nginx combined
#                       format for the window, read once at the end
#   --out FILE          also write the report to FILE
#   --remove-self       delete this script when it finishes, for a copy placed
#                       on a host just to take one measurement
#
# The database figures come from pg_stat_database and pg_stat_user_tables, so
# the role needs only to connect. Statistics are cumulative, so the report
# shows the difference between the first and last sample.
set -euo pipefail

DURATION=900
INTERVAL=30
# shellcheck disable=SC2016 # expanded by the sh -c in sql
PSQL_CMD='psql "$DATABASE_URL"'
METRICS_URL=""
ACCESS_LOG_CMD=""
OUT=""
REMOVE_SELF=0

usage() {
  sed -n '2,31p' "$0" | sed 's/^# \{0,1\}//'
}

while [ $# -gt 0 ]; do
  case "$1" in
    --duration)    DURATION="${2:?--duration needs a value}"; shift 2 ;;
    --interval)    INTERVAL="${2:?--interval needs a value}"; shift 2 ;;
    --psql)        PSQL_CMD="${2:?--psql needs a value}"; shift 2 ;;
    --metrics)     METRICS_URL="${2:?--metrics needs a value}"; shift 2 ;;
    --access-log)  ACCESS_LOG_CMD="${2:?--access-log needs a value}"; shift 2 ;;
    --out)         OUT="${2:?--out needs a value}"; shift 2 ;;
    --remove-self) REMOVE_SELF=1; shift ;;
    -h|--help)     usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; echo >&2; usage >&2; exit 2 ;;
  esac
done

WORK="$(mktemp -d)"
SELF="$(readlink -f "$0")"

cleanup() {
  rm -rf "$WORK"
  if [ "$REMOVE_SELF" -eq 1 ]; then
    rm -f "$SELF"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

sql() {
  sh -c "$PSQL_CMD -X -q -A -t -F, -v ON_ERROR_STOP=1"
}

# db_sample appends one line per sample: epoch, then the database counters,
# then connections by state.
db_sample() {
  sql <<'SQL'
SELECT extract(epoch FROM now())::bigint, d.xact_commit, d.xact_rollback,
       d.tup_returned, d.tup_fetched, d.tup_inserted, d.tup_updated, d.tup_deleted,
       d.blks_read, d.blks_hit,
       (SELECT count(*) FROM pg_stat_activity a WHERE a.datname = current_database()),
       (SELECT count(*) FROM pg_stat_activity a WHERE a.datname = current_database() AND a.state = 'active')
FROM pg_stat_database d WHERE d.datname = current_database();
SQL
}

table_sample() {
  sql <<'SQL'
SELECT schemaname || '.' || relname, coalesce(seq_scan, 0), coalesce(idx_scan, 0),
       n_tup_ins, n_tup_upd, n_tup_del
FROM pg_stat_user_tables;
SQL
}

metrics_sample() {
  local now
  now="$(date +%s)"
  curl -fsS --max-time 5 "$METRICS_URL" 2>/dev/null | awk -v t="$now" '
    /^archie_http_requests_total/ { split($1, a, "\""); http[a[2]] = $2 }
    /^archie_http_requests_in_flight / { inflight = $2 }
    /^archie_http_request_duration_seconds_sum / { dsum = $2 }
    /^archie_http_request_duration_seconds_count / { dcount = $2 }
    /^go_goroutines / { gor = $2 }
    /^go_memstats_heap_inuse_bytes / { heap = $2 }
    /^go_memstats_sys_bytes / { sys = $2 }
    /^go_gc_cycles_total / { gc = $2 }
    END {
      if (gor == "") exit 1
      printf "%s|%d|%d|%d|%d|%d|%d|%.6f|%d|%d|%d|%d|%d\n", t, http["2xx"], http["3xx"], http["4xx"], http["5xx"], http["other"],
        inflight, dsum, dcount, gor, heap, sys, gc
    }' >>"$WORK/metrics" || echo "metrics: no sample at $now" >>"$WORK/warnings"
}

sample() {
  db_sample >>"$WORK/db"
  [ -z "$METRICS_URL" ] || metrics_sample
}

echo "Watching for ${DURATION}s, sampling every ${INTERVAL}s." >&2
if ! table_sample >"$WORK/tables.start"; then
  echo "cannot query the database; check --psql" >&2
  exit 1
fi
sample
end=$(( $(date +%s) + DURATION ))
while :; do
  left=$(( end - $(date +%s) ))
  [ "$left" -gt 0 ] || break
  sleep "$(( left < INTERVAL ? left : INTERVAL ))"
  sample
done
table_sample >"$WORK/tables.end"
[ -z "$ACCESS_LOG_CMD" ] || sh -c "$ACCESS_LOG_CMD" >"$WORK/access" 2>/dev/null || echo "access log: command failed" >>"$WORK/warnings"

report() {
  awk -F, '
    NR == 1 { split($0, f); next }
    { split($0, l); if ($11 > peak) peak = $11; if ($12 > apeak) apeak = $12 }
    END {
      s = l[1] - f[1]; if (s <= 0) { print "Database: fewer than two samples"; exit }
      if (f[11] > peak) peak = f[11]
      printf "Database over %d s\n", s
      printf "  transactions      %10.2f/s  (%d committed, %d rolled back)\n", (l[2]-f[2]+l[3]-f[3])/s, l[2]-f[2], l[3]-f[3]
      printf "  rows read         %10.2f/s  (returned %d, fetched %d)\n", (l[4]-f[4]+l[5]-f[5])/s, l[4]-f[4], l[5]-f[5]
      printf "  rows written      %10.2f/s  (inserted %d, updated %d, deleted %d)\n", (l[6]-f[6]+l[7]-f[7]+l[8]-f[8])/s, l[6]-f[6], l[7]-f[7], l[8]-f[8]
      hit = l[10]-f[10]; rd = l[9]-f[9]
      if (hit + rd > 0) printf "  cache hit ratio   %10.2f%%\n", 100*hit/(hit+rd)
      printf "  connections       %10d peak, %d active at most\n", peak, apeak
    }' "$WORK/db"

  echo
  echo "Busiest tables (scans and writes per second over the window)"
  s=$(( $(tail -n1 "$WORK/db" | cut -d, -f1) - $(head -n1 "$WORK/db" | cut -d, -f1) ))
  awk -F, -v s="$s" '
    NR == FNR { st[$1] = $0; next }
    {
      split(st[$1], a, ",")
      scans = ($2 - a[2]) + ($3 - a[3]); writes = ($4 - a[4]) + ($5 - a[5]) + ($6 - a[6])
      if (scans + writes > 0 && s > 0)
        printf "  %-45s %8.2f scans/s %8.2f writes/s  (seq %d, idx %d)\n", $1, scans/s, writes/s, $2 - a[2], $3 - a[3]
    }' "$WORK/tables.start" "$WORK/tables.end" | sort -k2 -rn | head -20

  if [ -s "$WORK/metrics" ]; then
    echo
    awk -F'|' '
      NR == 1 { split($0, f); hmin = $11; hmax = $11; smax = $12; gmin = $10; gmax = $10 }
      { split($0, l)
        if ($11 < hmin) hmin = $11; if ($11 > hmax) hmax = $11
        if ($12 > smax) smax = $12
        if ($10 < gmin) gmin = $10; if ($10 > gmax) gmax = $10 }
      END {
        s = l[1] - f[1]; if (s <= 0) { print "Process: fewer than two samples"; exit }
        n = 0; for (i = 2; i <= 6; i++) n += l[i] - f[i]
        printf "Process and HTTP over %d s\n", s
        printf "  HTTP requests     %10.2f/s  (2xx %d, 3xx %d, 4xx %d, 5xx %d, other %d)\n", n/s, l[2]-f[2], l[3]-f[3], l[4]-f[4], l[5]-f[5], l[6]-f[6]
        c = l[9] - f[9]
        if (c > 0) printf "  mean latency      %10.1f ms\n", 1000*(l[8]-f[8])/c
        printf "  heap in use       %10.1f to %.1f MiB\n", hmin/1048576, hmax/1048576
        printf "  from the OS       %10.1f MiB peak (heap in use is %.0f%% of it at the end)\n", smax/1048576, 100*l[11]/l[12]
        printf "  goroutines        %10d to %d\n", gmin, gmax
        printf "  GC cycles         %10.2f/min\n", 60*(l[13]-f[13])/s
      }' "$WORK/metrics"
  fi

  if [ -s "$WORK/access" ]; then
    echo
    echo "HTTP requests by method and path (access log)"
    awk '{ split($0, q, "\""); split(q[2], r, " "); p = r[2]; sub(/\?.*/, "", p)
           gsub(/[0-9a-f]+-[0-9a-f]+-[0-9a-f]+-[0-9a-f]+-[0-9a-f]+/, "{id}", p)
           if (r[1] != "") n[r[1] " " p]++ }
         END { for (k in n) printf "  %6d  %s\n", n[k], k }' "$WORK/access" | sort -rn | head -20
  fi

  if [ -s "$WORK/warnings" ]; then
    echo
    echo "Warnings"
    sort "$WORK/warnings" | uniq -c | sed 's/^/  /'
  fi
}

if [ -n "$OUT" ]; then
  report | tee "$OUT"
else
  report
fi
