#!/bin/sh
set -eu
O2="${O2_URL:-http://openobserve:5080}"
ORG="${O2_ORG:-default}"
DIR="${SETUP_DIR:-/setup}"
TMP="${TMPDIR:-/tmp}"
AUTH="$ZO_ROOT_USER_EMAIL:$ZO_ROOT_USER_PASSWORD"

api() { curl -sS -u "$AUTH" -H 'Content-Type: application/json' "$@"; }

send() {
  code=$(api -o "$TMP/out" -w '%{http_code}' "$@")
  case "$code" in 2*) return 0 ;; *) echo "HTTP $code from $*: $(cat "$TMP/out")" >&2; return 1 ;; esac
}

until curl -fsS "$O2/healthz" >/dev/null 2>&1; do echo "waiting for $O2"; sleep 3; done

id_by_name() {
  api -f "$1" | tr '{' '\n' | grep "\"$2\":\"$3\"" | sed -n "s/.*\"$4\":\"\([^\"]*\)\".*/\1/p" | head -n1
}

upsert_by_name() {
  code=$(api -o "$TMP/out" -w '%{http_code}' -X PUT "$O2/api/$ORG/$1/$2" -d @"$3")
  case "$code" in
    2*) echo "updated $1/$2" ;;
    *) send -X POST "$O2/api/$ORG/$1" -d @"$3" && echo "created $1/$2" ;;
  esac
}

sed "s|__BASIC_AUTH__|$(printf '%s' "$AUTH" | base64 | tr -d '\n')|" "$DIR/destination.json" > "$TMP/destination.json"
upsert_by_name alerts/templates kachabazar-alert "$DIR/template.json"
upsert_by_name alerts/destinations kachabazar-alerts-fired "$TMP/destination.json"

old=$(id_by_name "$O2/api/v2/$ORG/alerts" name kachabazar-payments-error-rate alert_id)
[ -n "$old" ] && send -X DELETE "$O2/api/v2/$ORG/alerts/$old"
send -X POST "$O2/api/v2/$ORG/alerts" -d @"$DIR/alert.json"
echo "alert kachabazar-payments-error-rate $([ -n "$old" ] && echo replaced || echo created)"

old=$(id_by_name "$O2/api/$ORG/dashboards" title "kachabazar overview" dashboard_id)
[ -n "$old" ] && send -X DELETE "$O2/api/$ORG/dashboards/$old"
send -X POST "$O2/api/$ORG/dashboards" -d @"$DIR/dashboard.json"
echo "dashboard \"kachabazar overview\" $([ -n "$old" ] && echo replaced || echo created)"
