#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 3 || ! $1 =~ ^(minic|podman|docker)$ || ! $2 =~ ^(cold|cached)$ ]]; then
    echo 'Usage: benchmark.sh {minic|podman|docker} {cold|cached} OUTPUT_DIRECTORY' >&2
    exit 2
fi
engine=$1
phase=$2
mkdir -p "$3"
output=$(cd "$3" && pwd)
root=$(cd "$(dirname "$0")/.." && pwd)
sample="$root/examples/postgres/compose.yaml"
minic=${MINIC_BIN:-"$root/minic"}
port=${APP_PORT:-18080}
platform=$(uname -s)
compose=(docker compose)
runtime=(docker)
if [[ $engine != docker ]]; then
    runtime=(podman --remote=false)
    if [[ $platform == Darwin ]]; then runtime=(podman --connection minic); fi
fi
if [[ $engine == minic ]]; then compose=("$minic"); fi

if [[ -e $output/measurement.txt ]]; then
    echo 'Use a fresh output directory for each run.' >&2
    exit 2
fi
if curl -fsS --max-time 2 "http://127.0.0.1:$port/" >/dev/null 2>&1; then
    echo 'The test port already serves traffic. Stop the previous run.' >&2
    exit 2
fi
work=$(mktemp -d)
# Compose normally publishes to all interfaces. Match the minic default.
sed 's/\${APP_PORT:-18080}:8080/127.0.0.1:${APP_PORT:-18080}:8080/' "$sample" > "$work/compose.yaml"
export APP_PORT="$port"
export POSTGRES_PASSWORD=minic-local-demo
project=$(cd "$work" && pwd -P)/compose.yaml
dir=$(basename "$(dirname "$project")")
slug=$(printf %s "$dir" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9_-]+/-/g; s/^[-_]+//; s/[-_]+$//' | cut -c1-32 | sed -E 's/[-_]+$//')
if [[ -z $slug || ! $slug =~ ^[a-z0-9] ]]; then slug=minic; fi
if [[ $platform == Linux ]]; then
    hash=$(printf %s "$project" | sha256sum)
else
    hash=$(printf %s "$project" | shasum -a 256)
fi
project_id=$slug-${hash:0:8}
baseline=benchmark-${hash:0:16}
sampler=
cleanup() {
    if [[ -n $sampler ]]; then kill "$sampler" 2>/dev/null || true; wait "$sampler" 2>/dev/null || true; fi
    case $engine in
        minic)
            "$minic" -f "$project" down >/dev/null 2>&1 || true
            "${runtime[@]}" volume rm "$project_id-vol-db-data" >/dev/null 2>&1 || true
            ;;
        podman)
            "${runtime[@]}" stop --ignore "$baseline-web" "$baseline-db" >/dev/null 2>&1 || true
            "${runtime[@]}" rm --ignore "$baseline-web" "$baseline-db" >/dev/null 2>&1 || true
            "${runtime[@]}" network rm "$baseline" >/dev/null 2>&1 || true
            "${runtime[@]}" volume rm "$baseline" >/dev/null 2>&1 || true
            ;;
        docker) "${compose[@]}" -p "$baseline" -f "$project" down --volumes >/dev/null 2>&1 || true ;;
    esac
    rm -r "$work"
}
trap cleanup EXIT
"${runtime[@]}" version > "$output/engine-version.txt"
uname -sm > "$output/host-version.txt"
if [[ $platform == Darwin ]]; then sw_vers >> "$output/host-version.txt"; fi
for image in docker.io/library/postgres:17-alpine docker.io/library/adminer:5; do
    if "${runtime[@]}" image inspect "$image" >/dev/null 2>&1; then
        if [[ $phase == cached ]]; then continue; fi
        echo "Image already cached: $image. Use a fresh backend for a cold run." >&2
        exit 2
    elif [[ $phase == cached ]]; then
        "${runtime[@]}" pull "$image" >>"$output/setup.log" 2>&1
    fi
done

host_memory() {
    if [[ $platform == Linux ]]; then
        awk '/^(MemTotal|MemAvailable):/ {print}' /proc/meminfo
    else
        vm_stat
    fi
}
runtime_processes() {
    awk '{
        name = $4
        sub(/^.*\//, "", name)
        if (name ~ /^(minic|podman|vfkit|gvproxy|krunkit|conmon|crun|runc|pasta|rootlessport|slirp4netns|aardvark-dns|docker|dockerd|com\.docker\..*|containerd.*|postgres|php)$/) {
            print $1, $2, $3, name
        }
    }'
}
sample_runtime_rss() {
    ps -axo pid=,ppid=,rss=,comm= | awk -v engine="$engine" '{
        name = $4
        sub(/^.*\//, "", name)
        if (engine == "docker" && name ~ /^(Docker|com\.docker\..*|dockerd|containerd.*|vpnkit)$/ ||
            engine != "docker" && name ~ /^(podman|vfkit|gvproxy|krunkit|conmon|pasta|rootlessport|slirp4netns|aardvark-dns)$/) {
            rss += $3
            count++
        }
    } END {printf "%d\t%d\n", rss, count}'
}
snapshot() {
    host_memory > "$output/host-$1.txt"
    ps -axo pid=,ppid=,rss=,comm= | runtime_processes > "$output/processes-$1.txt"
    if [[ $platform == Darwin && $engine != docker ]]; then
        podman machine ssh minic "grep -E '^(MemTotal|MemAvailable):' /proc/meminfo" > "$output/guest-$1.txt"
        podman machine ssh minic "ps -axo pid=,ppid=,rss=,comm=" | runtime_processes > "$output/guest-processes-$1.txt"
    fi
}
plain_podman_up() {
    "${runtime[@]}" network create "$baseline"
    "${runtime[@]}" volume create "$baseline"
    "${runtime[@]}" run -d --name "$baseline-db" --network "$baseline" --network-alias db \
        --memory 192m --volume "$baseline:/var/lib/postgresql/data" \
        --env POSTGRES_DB=minic --env POSTGRES_USER=minic \
        --env "POSTGRES_PASSWORD=${POSTGRES_PASSWORD:-minic-local-demo}" \
        --health-cmd '["pg_isready","-h","127.0.0.1","-U","minic","-d","minic"]' \
        --health-interval 2s --health-timeout 2s --health-retries 15 docker.io/library/postgres:17-alpine
    for attempt in {1..120}; do
        if [[ $("${runtime[@]}" inspect --format '{{.State.Health.Status}}' "$baseline-db") == healthy ]]; then break; fi
        if (( attempt == 120 )); then return 1; fi
        sleep 1
    done
    "${runtime[@]}" run -d --name "$baseline-web" --network "$baseline" --network-alias web \
        --memory 96m --publish "127.0.0.1:$port:8080" --env ADMINER_DEFAULT_SERVER=db docker.io/library/adminer:5
}
snapshot idle
idle_rss=$(sample_runtime_rss)
printf 'epoch_seconds\truntime_rss_kib\tprocess_count\n' > "$output/runtime-rss.tsv"
(
    while true; do
        now=$(date +%s)
        rss=$(sample_runtime_rss)
        printf '%s\t%s\n' "$now" "$rss" >> "$output/runtime-rss.tsv"
        printf '%s\n' "$now"
        host_memory
        sleep 1
    done
) > "$output/host-samples.txt" &
sampler=$!
timestamp_ns() {
    if [[ $platform == Linux ]]; then date +%s%N; else
        python3 -c 'import time; print(time.time_ns())'
    fi
}
start=$(timestamp_ns)
case $engine in
    minic) "$minic" -f "$project" up ;;
    podman) plain_podman_up ;;
    docker) "${compose[@]}" -p "$baseline" -f "$project" up -d ;;
esac >"$output/start.log" 2>&1
for retry in {1..90}; do
    if curl --max-time 2 -fsS -o /dev/null "http://127.0.0.1:$port/"; then break; fi
    if (( retry == 90 )); then echo 'App did not become ready' >&2; exit 1; fi
    sleep 1
done
elapsed=$(( $(timestamp_ns) - start ))
if (( elapsed <= 0 )); then
    echo 'Host clock moved during the run. Run the benchmark again.' >&2
    exit 1
fi
awk -v engine="$engine" -v phase="$phase" -v ns="$elapsed" 'BEGIN {
    printf "engine=%s\nphase=%s\nseconds_to_http_ready=%.3f\n", engine, phase, ns/1000000000
}' > "$output/measurement.pending"
snapshot ready
for _ in {1..30}; do
    curl --max-time 3 -fsS -o /dev/null "http://127.0.0.1:$port/"
    sleep 0.2
done
snapshot under-load
for image in docker.io/library/postgres:17-alpine docker.io/library/adminer:5; do
    printf '%s ' "$image"
    "${runtime[@]}" image inspect --format '{{.Id}}' "$image"
done > "$output/images.txt"
kill "$sampler" 2>/dev/null || true
wait "$sampler" 2>/dev/null || true
sampler=
awk -v idle="${idle_rss%%$'\t'*}" '
    BEGIN {peak = idle}
    NR > 1 && $2 > peak {peak = $2}
    END {
        printf "runtime_idle_rss_mib=%.1f\nruntime_sampled_peak_rss_mib=%.1f\n", idle/1024, peak/1024
    }
' "$output/runtime-rss.tsv" >> "$output/measurement.pending"
mv "$output/measurement.pending" "$output/measurement.txt"
printf 'Measurements written to %s\n' "$output"
