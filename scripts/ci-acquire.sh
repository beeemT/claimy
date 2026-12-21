#!/usr/bin/env bash
set +x
set -u

fail() {
  printf '%s\n' "$1" >&2
  exit 2
}

[[ -n "${CLAIMY_URL:-}" ]] || fail 'CLAIMY_URL is required'
[[ -n "${CLAIMY_ID_TOKEN:-}" ]] || fail 'CLAIMY_ID_TOKEN is required'
[[ -n "${CLAIMY_GROUP:-}" ]] || fail 'CLAIMY_GROUP is required'
[[ -n "${CLAIMY_REQUEST_ID:-}" ]] || fail 'CLAIMY_REQUEST_ID is required'
[[ -n "${CLAIMY_ENVIRONMENTS:-}" ]] || fail 'CLAIMY_ENVIRONMENTS is required'
command -v jq >/dev/null 2>&1 || fail 'jq is required'
command -v curl >/dev/null 2>&1 || fail 'curl is required'
command -v mktemp >/dev/null 2>&1 || fail 'mktemp is required'

tmp=$(mktemp -d) || exit 2
trap 'rm -rf "$tmp"' EXIT
response=$tmp/response
wait_timeout=${CLAIMY_WAIT_TIMEOUT:-}
payload=$(jq -cn \
  --arg group "$CLAIMY_GROUP" \
  --arg app "${CLAIMY_APP:-}" \
  --arg expiry "${CLAIMY_EXPIRES_AT:-}" \
  --arg wait "$wait_timeout" \
  --arg requestId "$CLAIMY_REQUEST_ID" \
  --argjson environments "$CLAIMY_ENVIRONMENTS" \
  '{group:$group,environments:$environments,requestId:$requestId}
   + (if $app == "" then {} else {app:$app} end)
   + (if $expiry == "" then {} else {expiresAt:$expiry} end)
   + (if $wait == "" then {} else {waitTimeout:$wait} end)') || exit 2

auth() {
  printf 'header = "Authorization: Bearer %s"\n' "$CLAIMY_ID_TOKEN"
}

base=${CLAIMY_URL%/}
options=(--silent --show-error --config - --output "$response" --write-out '%{http_code}')
if [[ -n "$wait_timeout" ]]; then
  options+=(--max-time 30 --retry 2 --retry-max-time 60 --retry-all-errors)
fi
status=$(auth | curl "${options[@]}" --request POST \
  --header 'Content-Type: application/json' --data-binary "$payload" "$base/v1/claims/acquire") || exit 2

if [[ "$status" == 202 && -n "$wait_timeout" ]]; then
  ticket=$(jq -ers 'select(length == 1) | .[0] | select(.status == "queued" and (has("claim") | not))
    | .ticketId | select(type == "string" and length == 36)' "$response") || exit 2
  [[ "$ticket" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]] || fail 'Invalid queue ticket ID'
  ticket_url=$base/v1/queue/$ticket
  pid=
  trap '
    trap - INT TERM
    if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null; fi
    auth | curl --silent --config - --max-time 5 --request DELETE "$ticket_url" >/dev/null
    exit 2
  ' INT TERM
  method=GET
  url="$ticket_url?wait=20s"
  while :; do
    # Bash can interrupt wait immediately, even when only the shell receives SIGTERM.
    auth | curl "${options[@]}" --request "$method" "$url" > "$tmp/status" &
    pid=$!
    wait "$pid" || exit 2
    pid=
    status=$(<"$tmp/status")
    [[ "$status" == 200 ]] || fail "Queue request failed: HTTP $status"
    state=$(jq -ers --arg ticket "$ticket" 'select(length == 1) | .[0] | select(.ticketId == $ticket)
      | select(.status == "acquired" or (has("claim") | not))
      | .status | select(test("^[a-z]+\\z"))' "$response") || exit 2
    case "$state" in
      queued|granted)
        [[ "$method" == GET ]] || fail 'Invalid acknowledgement response'
        if [[ "$state" == granted ]]; then
          method=POST
          url=$ticket_url/ack
        fi
        ;;
      expired|cancelled) exit 1 ;;
      acquired)
        claim=$(jq -er '.claim | select((.activeNow | type) == "boolean")
          | .id | select(type == "string" and length == 36)' "$response") || exit 2
        [[ "$claim" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]] || fail 'Invalid acquired claim ID'
        if jq -e '.claim.activeNow == false' "$response" >/dev/null; then exit 1; fi
        printf '%s\n' "$claim" || exit 2
        exit 0
        ;;
      *) fail 'Invalid queue status' ;;
    esac
  done
fi

[[ "$status" == 200 ]] || fail "Claim request failed: HTTP $status"
jq -e '
  if .acquired == true then
    (.claim | type) == "object"
    and (.claim.activeNow | type) == "boolean"
    and (.claim.id | type) == "string"
    and (.claim.id | length) > 0
    and ((.conflicts // []) | type) == "array"
    and ((.conflicts // []) | length) == 0
  elif .acquired == false then
    (has("claim") | not)
    and (.conflicts | type) == "array"
    and (.conflicts | length) > 0
  else false end
' "$response" >/dev/null || exit 2
if jq -e '.acquired == false or .claim.activeNow == false' "$response" >/dev/null; then exit 1; fi
jq -er '.claim.id' "$response" || exit 2
exit 0
