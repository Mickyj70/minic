# minic

Run and manage Compose projects with rootless Podman. minic starts a Linux VM on demand on Apple Silicon Macs and runs directly on Linux. Use it to bring up an app and database, inspect their containers in the terminal, or deploy them as services on a Linux host.

minic is an early preview. [v0.4.0](https://github.com/Mickyj70/minic/releases/tag/v0.4.0) adds `minic restart`, `minic pull`, `env_file:` support, host bind mounts, automatic Docker Hub image qualification, and richer `minic doctor` diagnostics, and is available through Homebrew on Apple Silicon.

[Installation](#installation) · [Quickstart](#quickstart) · [Terminal dashboard](#terminal-dashboard) · [Contributing](#contributing)

## Installation

**Apple Silicon macOS**

```sh
brew tap Mickyj70/minic
brew trust --formula Mickyj70/minic/minic
brew install Mickyj70/minic/minic
minic --version
```

The formula installs Podman. For release archives, check [GitHub Releases](https://github.com/Mickyj70/minic/releases).

**Linux** — Install rootless Podman with cgroup v2 support through your distribution. Download the Linux AMD64 or ARM64 archive from Releases, verify it against `SHA256SUMS`, and extract it. Run `./minic` from the extracted directory or put the executable on your `PATH`.

**From source** — Install Go 1.25 or later and Podman. On Mac, use Podman with Apple Virtualization support.

```sh
git clone https://github.com/Mickyj70/minic.git
cd minic
go build -o minic .
./minic --version
```

## Quickstart

The bundled example starts PostgreSQL and Adminer. For Homebrew, copy the sample to a stable project directory so its volume keeps the same identity when the package upgrades. If a demo Compose file already exists, reuse it.

```sh
mkdir -p ~/minic-demo
cp -n "$(brew --prefix minic)/share/minic/examples/postgres/compose.yaml" ~/minic-demo/
cd ~/minic-demo
minic doctor
minic up --timing
minic ps
```

For a source build or an extracted archive, run `./minic -f examples/postgres/compose.yaml up` from its directory.

Open [Adminer](http://127.0.0.1:18080/) and choose **PostgreSQL**. Enter `db` as the server, `minic` as the username and database, and `minic-local-demo` as the password. The first startup downloads any missing VM and container images.

Run `minic logs --tail 50 db` for recent output or `minic logs --follow db` to watch new lines. Press Ctrl+C to leave the log stream. Run `minic exec db psql -U minic` to execute a command inside a running service container (pass `-T` to disable TTY allocation, or `-u` / `-w` for user and working directory). Run `minic down` from the demo directory to remove the project's containers while retaining its named volumes (pass `-v` / `--volumes` to also remove project-owned volumes). On Mac, `minic down --stop-vm` or `minic vm stop` frees the guest's memory once its containers are stopped.

On Mac, `minic vm status` shows the guest state. The default reservation is 2 vCPUs and 2048 MiB. Before initial VM creation, use `minic vm start --cpus 2 --memory 1024` to choose a 1 GiB guest. To automatically stop the VM after it sits idle with no running containers, run `minic vm config --idle-timeout 30m` (or `off` to disable). If Podman starts the VM but minic cannot connect, check `podman machine inspect minic` and `podman --connection minic version`. [Known Podman first-boot issue](https://github.com/podman-container-tools/podman/issues/28439)

## Terminal dashboard

Run `./minic tui` with a source build to see running and stopped containers on the active rootless Podman connection. Pass `-f path/to/compose.yaml` if you also want project controls. Quitting the dashboard leaves services running. With an empty inventory and a loaded Compose file, press `u` to start the project directly.

| Key | Action |
| --- | --- |
| ↑ / ↓, `/` | Select a container or filter the inventory |
| Tab | Cycle through Overview, Logs, Resources, and Projects |
| Enter, then `s`, `x`, or `r` | Open container actions, then start, stop, or restart an interactive minic container |
| `u` / `d` in Projects | Bring the Compose project up or confirm shutdown |
| `v` / `V` on Mac | Start or request to stop the minic VM |
| `q` | Quit the dashboard |

The inventory shows health, CPU, and memory where Podman reports them. Resource sampling runs independently of inventory refresh. The Resources tab shows sample age and warns when readings may be stale. The Logs view follows the selected running container and shows recent output for stopped containers. Overview shows the last health probe when Podman reports one. Quadlet and externally managed containers are view-only. New minic containers display a project and service name, while Details retains the original IDs.

## Run your own project

Point a `compose.yaml` at a prebuilt Linux image matching the host architecture. Apple Silicon uses Linux ARM64 images.

```yaml
services:
  api:
    image: "${BACKEND_IMAGE:?Set BACKEND_IMAGE}"
    ports:
      - "8080:3000"
```

Set `BACKEND_IMAGE` in your shell or the project's `.env`. Configure the application to listen on `0.0.0.0:3000` inside the container, then run `minic doctor` and `minic up`. Open `http://127.0.0.1:8080` on the host. Use the database service name, such as `db`, as the hostname for container-to-container connections.

| Compose field | Supported behavior |
| --- | --- |
| `image` | Pull missing images and reuse cached images. Short Docker Hub names (such as `postgres:17-alpine` or `org/app:1`) are automatically qualified to `docker.io/` when pulling. Run `minic pull [service...]` to refresh image tags before running `up`. |
| `build` | Local image builds via `build: .` or `{ context, dockerfile, args, target }`. Run `minic build [service...]` or `minic up --build` to rebuild; `minic up` builds automatically when the image is missing. |
| `command`, `environment`, `env_file` | Nonempty command overrides, single-line environment values, and `env_file` paths (string, list, or `{ path, required }`). `environment` overrides `env_file`; shell variables take precedence over the project's `.env`. |
| `ports` | Fixed short-form TCP or UDP mappings. Host bindings default to `127.0.0.1`. |
| `volumes` | Declared named volumes and host bind mounts using short-form mounts (for example `./init.sql:/docker-entrypoint-initdb.d/init.sql:ro`), with optional read-only access. |
| `mem_limit` | Container memory limits through rootless Podman with cgroup v2. |
| `healthcheck`, `depends_on` | Exec or shell health checks, service start ordering, and health-aware dependency waits. |

minic supports one Compose file per command. Custom networks, profiles, and Compose secrets are outside the supported subset. Set top-level `name:` in `compose.yaml` for a stable, human-readable project and container prefix (for example `fundar-db`); otherwise minic derives `<directory>-<short-hash>` from the canonical Compose file path.

## Linux deployment

On a Linux host, `minic deploy` runs the project through rootless Podman and systemd Quadlet. Use a dedicated deployment account with subordinate UID and GID mappings, enable lingering for it with `loginctl enable-linger ACCOUNT`, and use a stable absolute path for the Compose file.

```sh
minic -f /path/to/compose.yaml doctor
minic -f /path/to/compose.yaml deploy
minic -f /path/to/compose.yaml ps
```

Use `down` before switching an interactive stack to Quadlet. For a public app, put an HTTPS reverse proxy in front of its loopback port, keep the database on the private project network, and test restoring backups into a fresh volume.

## Contributing

Bug reports, feature proposals, docs improvements, and fixes are welcome. Start with the [contributor guide](CONTRIBUTING.md), [browse existing issues](https://github.com/Mickyj70/minic/issues), or [open an issue](https://github.com/Mickyj70/minic/issues/new/choose). A small fix can go straight to a pull request.

See [benchmarks](BENCHMARKS.md) for measured startup and memory results and [maintainer notes](RELEASING.md) for the release process.

Licensed under the [Apache License 2.0](LICENSE).
