#!/bin/sh
set -eu
B="$O2_URL/api/default"
AUTH="$ZO_ROOT_USER_EMAIL:$ZO_ROOT_USER_PASSWORD"

api() { curl -sS -u "$AUTH" -H 'Content-Type: application/json' "$@"; }

send() {
  code=$(api -o /tmp/out -w '%{http_code}' "$@")
  case "$code" in 2*) return 0 ;; *) echo "HTTP $code from $*: $(cat /tmp/out)" >&2; return 1 ;; esac
}

field() { sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p" "$2" | head -n1; }

find_id() {
  api -f "$1" | tr '{' '\n' | grep "\"$2\":\"$3\"" | sed -n "s/.*\"$4\":\"\([^\"]*\)\".*/\1/p" | head -n1
}

apply() {
  if [ -n "$3" ]; then send -X PUT "$2" -d @"$4" && echo "updated $1"
  else send -X POST "$5" -d @"$4" && echo "created $1"; fi
}

until curl -fsS "$O2_URL/healthz" >/dev/null 2>&1; do echo "waiting for $O2_URL"; sleep 3; done

if ! api -f -o /dev/null "$B/streams/kachabazar/schema?type=logs" 2>/dev/null; then
  send -X POST "$B/streams/kachabazar?type=logs" -d @/setup/stream.json && echo "created stream kachabazar"
fi

sed "s|__BASIC_AUTH__|$(printf '%s' "$AUTH" | base64 | tr -d '\n')|" /setup/destination.json > /tmp/destination.json

for f in /setup/template.json /tmp/destination.json; do
  case "$f" in *template*) kind=alerts/templates ;; *) kind=alerts/destinations ;; esac
  n=$(field name "$f")
  send -X PUT "$B/$kind/$n" -d @"$f" 2>/dev/null && echo "updated $kind/$n" ||
    { send -X POST "$B/$kind" -d @"$f" && echo "created $kind/$n"; }
done

A="$O2_URL/api/v2/default/alerts"
for f in /setup/alert*.json; do
  n=$(field name "$f")
  id=$(find_id "$A" name "$n" alert_id)
  apply "alert $n" "$A/$id" "$id" "$f" "$A"
done

title=$(field title /setup/dashboard.json)
id=$(find_id "$B/dashboards" title "$title" dashboard_id)
hash=$([ -n "$id" ] && api -f "$B/dashboards/$id" | sed -n 's/.*"hash": *"\{0,1\}\([0-9]*\).*/\1/p' || true)
apply "dashboard $title" "$B/dashboards/$id?hash=$hash" "$id" /setup/dashboard.json "$B/dashboards"
