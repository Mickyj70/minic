# minic

minic runs Compose projects with a Go CLI and rootless Podman. On Apple Silicon Macs it starts a dedicated Linux guest on demand. On Linux it runs containers directly. The CLI exits after each command. Data in named volumes survives container replacement, project shutdown, and VM restarts.

## Install on Apple Silicon with Homebrew

```sh
brew tap Mickyj70/minic
brew trust --formula Mickyj70/minic/minic
brew install Mickyj70/minic/minic
minic --version
```

Homebrew installs Podman as a dependency. The [tap quickstart](https://github.com/Mickyj70/homebrew-minic#run-the-sample) shows how to run the bundled PostgreSQL example from a stable project directory. Linux binaries are available from [GitHub Releases](https://github.com/Mickyj70/minic/releases).

## Build from source and run

Build with Go 1.25 or later. Install Podman separately. On Apple Silicon, use a Podman release with the Apple Virtualization provider and support for `podman machine start --update-connection=false`.

```sh
brew install podman
git clone https://github.com/Mickyj70/minic.git
cd minic
go build -o minic .
./minic -f examples/postgres/compose.yaml doctor
./minic -f examples/postgres/compose.yaml up
./minic -f examples/postgres/compose.yaml ps
```

On Linux, install rootless Podman through your distribution and start with the clone step. Skip `vm stop` on Linux, where containers run directly on the host. To use a prebuilt archive, extract the package for your OS and architecture and run the bundled `./minic` and example from the extracted directory.

Open [Adminer](http://127.0.0.1:18080/) and select PostgreSQL. Enter `db` as the server and `minic` as the database and username. The local demo password is `minic-local-demo`. The database is reachable on the project network and has no published port.

```sh
./minic -f examples/postgres/compose.yaml logs db
./minic -f examples/postgres/compose.yaml down
./minic vm stop
```

The first `up` downloads the VM and images. After those downloads, cached projects can start offline. The VM remains available to other projects until you stop it. The default VM has 2 vCPUs and 2048 MiB of RAM. To choose different resources, run `./minic vm start --cpus 2 --memory 1024` before the first `up`. `vm status` shows the state. `vm stop` checks for running rootless containers and accepts `--force` when you intend to stop them with the VM. Keep Podman’s machine named `minic` for this tool.

### Run your own backend

Start with a prebuilt Linux ARM64 image or a multi-architecture image that includes ARM64. In your backend project, create a `compose.yaml` like this and set `BACKEND_IMAGE` to your image reference in the project’s `.env` or shell.

```yaml
services:
  api:
    image: "${BACKEND_IMAGE:?Set BACKEND_IMAGE}"
    ports:
      - "8080:3000"
```

Change `3000` to the port your app listens on inside the container. Configure the app to listen on `0.0.0.0` inside the container. The mapping makes it available at `http://127.0.0.1:8080` on the Mac. Add required app settings under `environment`. For a database in the same project, use the database service name as the hostname and follow the sample’s named volume and readiness check.

From the backend project directory, run the following with the path to your built minic binary.

```sh
MINIC=/absolute/path/to/minic
"$MINIC" doctor
"$MINIC" --timing up
"$MINIC" ps
"$MINIC" logs api
curl -i http://127.0.0.1:8080/
"$MINIC" down
"$MINIC" vm stop
```

`--timing` reports elapsed startup time, cumulative Podman command time, and dependency health waits. These measurements overlap because Podman calls also happen during health waits and VM checks. Keep the Compose file path stable so later runs find their existing volumes.

If Podman reports a successful VM start but minic cannot reach the guest, check `podman machine inspect minic` and `podman --connection minic version`. A fresh guest can fail in Fedora CoreOS initialization on Apple Silicon. [Upstream Podman issue](https://github.com/podman-container-tools/podman/issues/28439)

## Terminal dashboard

Run `minic tui` from any directory to see running and stopped containers on the active rootless Podman connection. On Mac, use `v` to start the dedicated VM or `V` to stop it once its containers are down. Quitting the dashboard keeps services running.

- Use the arrow keys to select a container and `/` to filter by name, image, project, state, or health. Clear the search with Backspace.
- Press Enter for start, stop, and restart actions on containers created by interactive minic. Containers managed by Quadlet or other tools are view-only.
- Use Tab to cycle through Overview, Logs, Resources, and Projects. Logs refresh for the selected container while the Logs view is open. Resource history shows recent CPU and memory snapshots for running containers.
- To manage a Compose project in the dashboard, run `minic tui -f compose.yaml`. In Projects, press `u` to create and start declared services, or `d` to confirm project shutdown. Named volumes are retained.

## Compose support

Use one `compose.yaml` or pass `-f PATH` before the command. The canonical file path determines the project ID and scopes containers, the network, and volumes. Keep the path stable to reuse existing data. Moving a file creates a separate project identity.

| Field | Supported behavior |
| --- | --- |
| `image` | Prebuilt image, preferably fully qualified and pinned to a digest. Missing images are pulled. Cached images are reused. To refresh a tag, pull it with Podman before running `up`. |
| `command`, `environment` | Nonempty string or list command overrides, and single-line Compose environment values. Multiline values and NUL bytes are rejected during validation. Shell environment takes precedence over the Compose directory’s `.env`. |
| `ports` | Fixed short-form host and container port, TCP or UDP. The default host address is `127.0.0.1`. |
| `volumes` | Declared named volumes in short-form mounts, optionally read-only. `down` keeps their contents. |
| `mem_limit` | Container memory limit via Podman and cgroup v2. |
| `healthcheck` | Exec or shell test, disable, intervals, timeout, retries, and start period. Include a test when overriding health settings. Start interval requires a backend offering the corresponding flag. |
| `depends_on` | Start order and `service_healthy` with a two-minute wait. |

Unsupported Compose keys fail before `up` starts the VM. Image builds, host binds, custom networks, profiles, multiple files, and Compose secrets are outside this subset. An interrupted `up` can be rerun. `logs` prints the latest 200 lines per service. If a project update fails, inspect its logs and rerun `up` after correcting the cause.

## Linux hosting

Install rootless Podman on a cgroup v2 host and verify the deployment account has subordinate UID and GID assignments. Use a Podman version with Quadlet and `Notify=healthy` support for deployment. As an administrator, enable lingering for a dedicated account with `loginctl enable-linger ACCOUNT`. SSH in as that account and run `minic -f /stable/path/compose.yaml doctor`, then `minic -f /stable/path/compose.yaml deploy`. If you trialed the project with `up`, run `down` before the first deploy.

`deploy` installs user Quadlet files under `~/.config/containers/systemd/PROJECT_ID/`, reloads the user manager, and starts the services. Redeploying may interrupt traffic. To remove a deployment, run `down` with the same project file. Put a production web application behind your host’s HTTPS reverse proxy and point it at the app’s loopback port. Keep the database on the project network and set fresh credentials before initializing a production volume. The included Adminer project is a local acceptance-test workload.

Run `minic ps` to find services and use `podman ps` to look up the database container name. Store backups on a separate disk or host and verify a restore into a fresh volume. For the sample, use the following commands after replacing the container names with the actual names. Stop app writes to the destination during restoration.

```sh
umask 077
podman exec SOURCE_DB_CONTAINER pg_dump -U minic -d minic -Fc > /separate-backups/minic.dump
podman exec -i FRESH_DB_CONTAINER pg_restore --exit-on-error -U minic -d minic < /separate-backups/minic.dump
```

## Maintainer release workflow

1. Merge the changes and push a version tag such as `v0.1.0` from the tested commit. The Release workflow builds all three archives, checks their hashes, and creates a GitHub draft.
2. Review the draft and publish the release. Download its `SHA256SUMS` and verify the macOS archive.
3. Generate the Mac formula with `scripts/homebrew-formula.sh v0.1.0 SHA256SUMS` and update `Formula/minic.rb` in the `Mickyj70/homebrew-minic` tap. Review the URL and checksum before publishing the formula.
4. Test the installed binary with `brew test Mickyj70/minic/minic` and copy the sample from `$(brew --prefix minic)/share/minic/examples/postgres/compose.yaml` to a stable project directory before running it. The copied file keeps its project identity when Homebrew upgrades minic.

## Test, measure, and release

[Development benchmarks](BENCHMARKS.md) record the initial 1 GiB measurements and test conditions.

- Run `go test -race ./...` and `go vet ./...`. With rootless Podman available, run `go build -o minic .` and `scripts/integration.sh`. On a dedicated Mac test VM, set `TEST_VM_RESTART=1` to test live-container refusal, VM restart, and volume persistence.
- Run `scripts/benchmark.sh minic cached OUT_DIR` on a dedicated test machine. Repeat for `podman` and `docker` with the same workload and runtime resource limits. The Podman baseline runs the same services using direct Podman commands. Run `cold` in a clean runtime with no workload images pulled. On Mac, start the guest first to compare container startup and record the VM boot separately. The script captures time to HTTP readiness, host memory samples and process snapshots, and Podman guest snapshots. Docker Desktop guest memory needs a separate measurement.
- For release, run the Mac and Linux integration checks and cold and cached comparisons. On a dedicated 1 GiB Linux VM, run `scripts/deploy-test.sh prepare ~/minic-test`, reboot, then run `scripts/deploy-test.sh verify ~/minic-test`. Publish the raw benchmark results with OS and engine versions. Use `GPG_KEY_ID=KEY scripts/release.sh v0.1.0` to package the Apple Silicon and Linux binaries and sign the checksums. Verify `SHA256SUMS.asc` with the release public key and then run `shasum -a 256 -c SHA256SUMS`.

Apache License 2.0.
