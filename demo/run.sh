#!/usr/bin/env bash
# Offline Vyom demo. See demo/README.md.
#
#   demo/run.sh          build, start the fake cloud, and set Vyom up with two scans
#   demo/run.sh start    start the fake cloud again (after a reboot), keeping the database
#   demo/run.sh stop     stop the fake cloud
#
# Everything lives in demo/.work (or $VYOM_DEMO_DIR) and only listens on 127.0.0.1.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
work=${VYOM_DEMO_DIR:-$repo/demo/.work}
pidfile=$work/fakecloud.pid

# Fake credentials: the same obviously fake values the provider tests use.
export VYOM_DEMO_AKAMAI_CLIENT_TOKEN=akab-client-token-0123456789abcdef
export VYOM_DEMO_AKAMAI_CLIENT_SECRET=c2VjcmV0LWNsaWVudC1zZWNyZXQtdmFsdWU=
export VYOM_DEMO_AKAMAI_ACCESS_TOKEN=akab-access-token-0123456789abcdef
export VYOM_DEMO_AZURE_KEY=ZmFrZS1hY2NvdW50LWtleS1mb3ItdGVzdHMtb25seQ==

stop() {
  if [[ -f $pidfile ]]; then
    kill "$(cat "$pidfile")" 2>/dev/null || true
    rm -f "$pidfile"
    echo "fake cloud stopped"
  fi
}

start() {
  stop >/dev/null
  echo "starting the fake cloud (generating images takes a few seconds)..."
  "$work/bin/fakecloud" >"$work/fakecloud.out" 2>"$work/fakecloud.log" &
  echo $! >"$pidfile"
  for _ in $(seq 1 600); do
    grep -q '^ready$' "$work/fakecloud.out" 2>/dev/null && { cat "$work/fakecloud.log"; return 0; }
    kill -0 "$(cat "$pidfile")" 2>/dev/null || break
    sleep 0.1
  done
  echo "the fake cloud did not start:" >&2
  cat "$work/fakecloud.log" >&2
  exit 1
}

# day N days before today (UTC), YYYY-MM-DD, with GNU or BSD date
day() { date -u -d "$1 days ago" +%F 2>/dev/null || date -u -v-"$1"d +%F; }

case ${1:-setup} in
stop) stop; exit 0 ;;
start)
  [[ -x $work/bin/fakecloud ]] || { echo "run demo/run.sh first" >&2; exit 1; }
  start; exit 0 ;;
setup) ;;
*) echo "usage: demo/run.sh [setup|start|stop]" >&2; exit 2 ;;
esac

stop >/dev/null
rm -rf "$work"
mkdir -p "$work/bin"
echo "building vyom and the fake cloud..."
(cd "$repo" && CGO_ENABLED=0 go build -tags nodynamic -o "$work/bin/vyom" ./cmd/vyom \
  && go build -o "$work/bin/fakecloud" ./demo/fakecloud)
start

cd "$work"
cat >vyom.yaml <<EOF
database:
  path: "$work/vyom.db"
logging:
  level: "warn"
server:
  host: "127.0.0.1"
  port: 8080
  auth: "token"
pricing:
  currency: "USD"
  bandwidth_per_gb: 0.02   # illustrative CDN price for the demo
EOF

vyom() { "$work/bin/vyom" "$@"; }
vyom init 2>/dev/null
id() { awk '/^ID: /{print $2}'; }
storage=$(vyom provider add storage azure_blob --name shop-media \
  --option account=devstoreaccount1 --option container=media \
  --option endpoint=http://127.0.0.1:18082/devstoreaccount1 \
  --credential account_key_env=VYOM_DEMO_AZURE_KEY 2>&1 | id)
cdn=$(vyom provider add cdn akamai --name shop-cdn \
  --option host=http://127.0.0.1:18081 --option cp_codes=123456 \
  --credential client_token_env=VYOM_DEMO_AKAMAI_CLIENT_TOKEN \
  --credential client_secret_env=VYOM_DEMO_AKAMAI_CLIENT_SECRET \
  --credential access_token_env=VYOM_DEMO_AKAMAI_ACCESS_TOKEN 2>&1 | id)
[[ -n $storage && -n $cdn ]] || { echo "adding the providers failed" >&2; exit 1; }
export VYOM_CDN_PROVIDER_ID=$cdn VYOM_STORAGE_PROVIDER_ID=$storage

cat >env.sh <<EOF
# source demo/.work/env.sh: puts the demo's vyom first on PATH and sets its credentials.
export PATH="$work/bin:\$PATH"
export VYOM_CDN_PROVIDER_ID=$cdn VYOM_STORAGE_PROVIDER_ID=$storage
export VYOM_DEMO_AKAMAI_CLIENT_TOKEN=$VYOM_DEMO_AKAMAI_CLIENT_TOKEN
export VYOM_DEMO_AKAMAI_CLIENT_SECRET=$VYOM_DEMO_AKAMAI_CLIENT_SECRET
export VYOM_DEMO_AKAMAI_ACCESS_TOKEN=$VYOM_DEMO_AKAMAI_ACCESS_TOKEN
export VYOM_DEMO_AZURE_KEY=$VYOM_DEMO_AZURE_KEY
cd "$work"
EOF

echo "scanning the month before the carousel launch ($(day 60) to $(day 30))..."
vyom scan --from "$(day 60)" --to "$(day 30)" >/dev/null
echo "scanning the month after ($(day 30) to $(day 0))..."
vyom scan --from "$(day 30)" --to "$(day 0)" >/dev/null
vyom token create --name demo --scope admin 2>/dev/null >dashboard-token.txt

cat <<EOF

Demo ready in $work

  source demo/.work/env.sh
  vyom report                          # the month after: what to fix first
  vyom correlate --from $(day 30) --to $(day 0)   # learned mapping, unmatched URLs
  vyom optimize --limit 10             # dry run: encode, measure, quality-check
  vyom serve                           # dashboard at http://127.0.0.1:8080
                                       # sign in with: $(cat dashboard-token.txt)

Stop the fake cloud with demo/run.sh stop; start it again with demo/run.sh start.
EOF
