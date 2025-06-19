#!/usr/bin/env bash
# Kill a worker mid-payment and watch its replacement recover. Then trigger a pause and check the cash gap.
# All data is fictional. The temporary cluster goes away on exit.
# KEEP=1 leaves the dashboard up until Ctrl-C.
set -euo pipefail
cd "$(dirname "$0")/.."
pilot=${PILOT:-bin/pilot}
pg=${PG_BIN:+$PG_BIN/}
tmp=$(mktemp -d "${TMPDIR:-/tmp}/pilot-demo-XXXXXX")
pids=()
cleanup() {
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  [ -f "$tmp/data/postmaster.pid" ] && "${pg}pg_ctl" -D "$tmp/data" -m immediate -w stop >/dev/null
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

fail() { echo "DEMO FAILED: $*" >&2; tail -n 20 "$tmp"/*.log >&2; exit 1; }
say() { printf '\n== %s\n' "$*"; }
db() { echo "host=$tmp dbname=pilot user=$1"; }
sql() { "${pg}psql" "$(db pilot_dash)" -X -q "$@"; }
wait_for() { # description, command...
  local what=$1; shift
  for _ in $(seq 150); do if "$@"; then return; fi; sleep 0.1; done
  fail "timed out waiting for $what"
}
listening() { grep -q 'msg=listening\|listening addr=' "$tmp/$1.log"; }
serve() { # name, args...: starts a server on a free port and sets $url
  local name=$1; shift
  "$pilot" "$@" -addr 127.0.0.1:0 >"$tmp/$name.log" 2>&1 & pids+=($!)
  wait_for "$name" listening "$name"
  url=http://$(sed -n 's/.*addr=\([0-9.:]*\).*/\1/p' "$tmp/$name.log" | head -1)
}
start_worker() {
  "$pilot" worker -db "$(db pilot_app)" -provider "$provider" -timeout 5s -lease 6s -retry 200ms >>"$tmp/worker.log" 2>&1 &
  worker=$!; pids+=("$worker")
}
post() { # path, token, body, key: prints the body, then the HTTP status
  curl -sS -m 10 -X POST -H "Authorization: Bearer $2" ${4:+-H "Idempotency-Key: $4"} -d "$3" -w '\nHTTP %{http_code}\n' "$api$1"
}
state() { [ "$(sql -At -c "SELECT state FROM payments WHERE id = '$id'")" = "$1" ]; }
provider_has_it() { curl -fsS -m 5 "$provider/payments/$id" >/dev/null 2>&1; }

"${pg}initdb" -D "$tmp/data" -U postgres -A trust -E UTF8 --locale=C --no-sync >"$tmp/pg.log" 2>&1 || fail initdb
"${pg}pg_ctl" -D "$tmp/data" -w -l "$tmp/pg.log" -o "-c listen_addresses='' -c timezone=UTC -k $tmp" start >/dev/null || fail "PostgreSQL start"
"${pg}createdb" -h "$tmp" -U postgres pilot
"$pilot" setup -db "$(db postgres)"
PILOT_WEBHOOK_SECRET=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'); export PILOT_WEBHOOK_SECRET
token() { "$pilot" session -db "$(db postgres)" -identity "$1"; }
C7=$(token C7) A=$(token A) B=$(token B)

serve api api -db "$(db pilot_app)"; api=$url
serve provider provider -events "$api/v1/provider/events" -delay 5s -duplicates 2; provider=$url
serve dashboard dashboard -db "$(db pilot_dash)"; dashboard=$url

body='{"institution":"bank-a","customer":"C7","payee":"M2","currency":"CAD","amount_minor":12500}'
say "1. C7 creates a payment, retries it, then changes the amount under the same key"
reply=$(post /v1/payments "$C7" "$body" demo-1); echo "$reply" | tail -1
id=$(echo "$reply" | sed -n 's/^{"id":"\([0-9a-f-]*\)".*/\1/p'); [ -n "$id" ] || fail "no payment id: $reply"
echo "payment $id"
post /v1/payments "$C7" "$body" demo-1 | tail -1
post /v1/payments "$C7" "${body/12500/12501}" demo-1

say "2. Approvals: creator C7, reviewer A, A again, reviewer B"
start_worker
for who in "$C7" "$A" "$A" "$B"; do post "/v1/payments/$id/approvals" "$who" "" | tail -1; done

say "3. SIGKILL the worker after the provider accepted and before it recorded the result"
wait_for "provider acceptance" provider_has_it
kill -KILL "$worker"; wait "$worker" 2>/dev/null || true
state submitting || fail "the worker recorded a result before it was killed"
echo "provider: accepted; our record: submitting; worker $worker: killed"

say "4. A new worker waits for the lease, asks the provider, and does not resend"
start_worker
wait_for "recovery" state accepted
curl -sS -m 5 -D - -o /dev/null "$provider/payments/$id" | grep -i x-mock-submissions
say "5. The settlement event is delivered twice, then once more with another amount"
curl -fsS -m 10 -X POST "$provider/simulate/$id/settled" || fail settle
curl -fsS -m 10 -X POST "$provider/simulate/$id/contradiction" || fail contradiction
sql -c "SELECT at::time(0), from_state, to_state, actor, detail FROM payment_history WHERE payment_id = '$id' ORDER BY id"
sql -c "SELECT entry_id, effect, side, account, currency, amount_minor FROM journal_entries e JOIN journal_lines l ON l.entry_id = e.id WHERE payment_id = '$id' ORDER BY 1, side DESC"
sql -c "SELECT id, kind, detail #> '{first,amount_minor}' AS first_amount, detail #> '{received,amount_minor}' AS second_amount FROM exceptions"
[ "$(sql -At -c "SELECT count(DISTINCT entry_id) || ' posting, ' || count(*) || ' lines, net ' || sum(CASE side WHEN 'debit' THEN amount_minor ELSE -amount_minor END) FROM journal_lines")" = "1 posting, 2 lines, net 0" ] || fail "journal"
echo "One posting, two balanced lines."

say "6. The redemption gate fails: the pilot pauses"
"$pilot" replay -db "$(db pilot_app)" -apply "redemption failed"
post /v1/payments "$C7" "$body" demo-2
echo "A return of the settled payment still goes through while paused:"
curl -fsS -m 10 -X POST "$provider/simulate/$id/returned" || fail return
sql -c "SELECT state, settled_event_minor, returned_event_minor, payee_net_minor, entries, status FROM reconciliation"
curl -fsS -m 10 "$dashboard/" | grep 'badge critical' >/dev/null || fail "dashboard does not show the pause"

say "7. Policy cases, liquidity shortfalls and the cost difference"
"$pilot" replay

say "Demo finished"
if [ "${KEEP:-}" = 1 ]; then echo "Dashboard: $dashboard (Ctrl-C stops everything)"; wait "${pids[2]}"; fi
