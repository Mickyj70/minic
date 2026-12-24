#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ! $1 =~ ^(prepare|verify|cleanup)$ || $(uname -s) != Linux ]]; then
    echo 'Usage on a dedicated Linux test VM: deploy-test.sh {prepare|verify|cleanup} STATE_DIR' >&2
    exit 2
fi
root=$(cd "$(dirname "$0")/.." && pwd)
minic=${MINIC_BIN:-"$root/minic"}
mode=$1
state=$2
if [[ $mode == prepare ]]; then
    umask 077
    mkdir "$state"
    mkdir "$state/source" "$state/destination"
    cp "$root/examples/postgres/compose.yaml" "$state/source/compose.yaml"
    cp "$state/source/compose.yaml" "$state/destination/compose.yaml"
    printf 'APP_PORT=18180\n' > "$state/source/.env"
    printf 'APP_PORT=18181\n' > "$state/destination/.env"
fi
state=$(cd "$state" && pwd -P)
project="$state/source/compose.yaml"
destination="$state/destination/compose.yaml"
if [[ ! -f $project || ! -f $destination ]]; then
    echo 'No deployment test project found in the state directory.' >&2
    exit 1
fi
unset APP_PORT POSTGRES_PASSWORD
project_id() {
    local dir slug hash
    dir=$(basename "$(dirname "$1")")
    slug=$(printf %s "$dir" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9_-]+/-/g; s/^[-_]+//; s/[-_]+$//' | cut -c1-32 | sed -E 's/[-_]+$//')
    if [[ -z $slug || ! $slug =~ ^[a-z0-9] ]]; then slug=minic; fi
    hash=$(printf %s "$1" | sha256sum)
    printf '%s-%s' "$slug" "${hash:0:8}"
}
id=$(project_id "$project")
destination_id=$(project_id "$destination")
run() { "$minic" -f "$project" "$@"; }
query() { podman exec "$1-db" psql -U minic -d minic -At -v ON_ERROR_STOP=1 -c "$2"; }
light_load() {
    for _ in {1..30}; do
        curl --retry 2 --retry-connrefused --max-time 5 -fsS -o /dev/null http://127.0.0.1:18180/
        sleep 0.2
    done
}
case $mode in
    prepare)
        run doctor
        run deploy
        query "$id" 'CREATE TABLE deployment_test (id integer); INSERT INTO deployment_test VALUES (42);'
        podman exec "$id-db" pg_dump -U minic -d minic -Fc > "$state/backup.dump"
        cat /proc/sys/kernel/random/boot_id > "$state/boot-id"
        light_load
        grep -E '^(MemTotal|MemAvailable):' /proc/meminfo
        echo 'Prepare passed. Reboot the test VM and run verify.'
        ;;
    verify)
        if [[ $(cat "$state/boot-id") == "$(cat /proc/sys/kernel/random/boot_id)" ]]; then
            echo 'Reboot the test VM before verifying.' >&2
            exit 1
        fi
        systemctl --user is-active "$id-web.service" "$id-db.service"
        light_load
        [[ $(query "$id" 'SELECT id FROM deployment_test') == 42 ]]
        "$minic" -f "$destination" up
        podman exec -i "$destination_id-db" pg_restore --exit-on-error -U minic -d minic < "$state/backup.dump"
        [[ $(query "$destination_id" 'SELECT id FROM deployment_test') == 42 ]]
        echo 'Reboot, persisted data, and restore verified.'
        ;;
    cleanup)
        run down
        "$minic" -f "$destination" down
        echo "Test data and backup retained in $state and the two named volumes."
        ;;
esac
