#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
minic=${MINIC_BIN:-"$root/minic"}
tmp=$(mktemp -d)
project="$tmp/one/compose.yaml"
second="$tmp/two/compose.yaml"
port=${APP_PORT:-18080}
second_port=${SECOND_APP_PORT:-18081}
export POSTGRES_PASSWORD=minic-local-demo
engine=(podman --remote=false)
if [[ $(uname -s) == Darwin ]]; then
    engine=(podman --connection minic)
fi
mkdir -p "$tmp/one" "$tmp/two"
cp "$root/examples/postgres/compose.yaml" "$project"
cp "$project" "$second"

# Compute identifiers from the same canonical filesystem paths used by minic.
project_id() {
    local path dir slug hash
    path="$(cd "$(dirname "$1")" && pwd -P)/$(basename "$1")"
    dir=$(basename "$(dirname "$path")")
    slug=$(printf %s "$dir" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9_-]+/-/g; s/^[-_]+//; s/[-_]+$//' | cut -c1-32 | sed -E 's/[-_]+$//')
    if [[ -z $slug || ! $slug =~ ^[a-z0-9] ]]; then slug=minic; fi
    if [[ $(uname -s) == Linux ]]; then
        hash=$(printf %s "$path" | sha256sum)
    else
        hash=$(printf %s "$path" | shasum -a 256)
    fi
    printf '%s-%s' "$slug" "${hash:0:8}"
}
id=$(project_id "$project")
other_id=$(project_id "$second")
cleanup() {
    local status=$?
    trap - EXIT
    if (( status != 0 )); then
        "$minic" -f "$project" ps >&2 || true
        "$minic" -f "$project" logs >&2 || true
    fi
    APP_PORT="$port" "$minic" -f "$project" down || true
    APP_PORT="$second_port" "$minic" -f "$second" down || true
    "${engine[@]}" volume rm "$id-vol-db-data" "$other_id-vol-db-data" >/dev/null 2>&1 || true
    rm -r "$tmp"
    exit "$status"
}
trap cleanup EXIT

run() { APP_PORT="$port" "$minic" -f "$project" "$@"; }
db_sql() { "${engine[@]}" exec "$id-db" psql -U minic -d minic -At -v ON_ERROR_STOP=1 -c "$1"; }
ready() {
    local url="http://127.0.0.1:$1/"
    for _ in {1..40}; do
        if curl -fsS -o /dev/null "$url"; then return; fi
        sleep 1
    done
    return 1
}

run doctor
run up
ready "$port"
[[ -z $("${engine[@]}" port "$id-db" 2>/dev/null) ]]
password=${POSTGRES_PASSWORD:-minic-local-demo}
touch "$tmp/cookies"
curl -fsSL -b "$tmp/cookies" -c "$tmp/cookies" -o "$tmp/web.html" \
    --data-urlencode 'auth[driver]=pgsql' --data-urlencode 'auth[server]=db' \
    --data-urlencode 'auth[username]=minic' --data-urlencode "auth[password]=$password" \
    --data-urlencode 'auth[db]=minic' "http://127.0.0.1:$port/"
if ! grep -q 'SQL command' "$tmp/web.html"; then
    echo 'Adminer did not show the authenticated database view' >&2
    exit 1
fi
db_sql "CREATE TABLE smoke (id int PRIMARY KEY); INSERT INTO smoke VALUES (42);"
old=$("${engine[@]}" container inspect --format '{{.Id}}' "$id-db")
run up
[[ $("${engine[@]}" container inspect --format '{{.Id}}' "$id-db") == "$old" ]]
APP_PORT="$second_port" "$minic" -f "$second" up
ready "$second_port"
"${engine[@]}" exec "$id-db" pg_dump -U minic -d minic -Fc > "$tmp/db.dump"
"${engine[@]}" exec -i "$other_id-db" pg_restore --exit-on-error -U minic -d minic < "$tmp/db.dump"
[[ $("${engine[@]}" exec "$other_id-db" psql -U minic -d minic -Atc 'SELECT id FROM smoke') == 42 ]]

run down
ready "$second_port"
run up
[[ $(db_sql 'SELECT id FROM smoke') == 42 ]]
[[ $("${engine[@]}" container inspect --format '{{.Id}}' "$id-db") != "$old" ]]
APP_PORT="$second_port" "$minic" -f "$second" down

if [[ ${TEST_VM_RESTART:-0} == 1 && $(uname -s) == Darwin ]]; then
    if "$minic" vm stop; then
        echo 'VM stop unexpectedly succeeded with live containers' >&2
        exit 1
    fi
    "$minic" vm stop --force
    [[ $("$minic" vm status) != running ]]
    run up
    [[ $(db_sql 'SELECT id FROM smoke') == 42 ]]
fi
echo 'App connectivity, isolation, reuse, persistence, and database restore passed.'
