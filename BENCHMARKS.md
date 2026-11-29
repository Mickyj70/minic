# Development benchmarks

One cached run per engine on an Apple Silicon Mac running macOS 27.2.1 and Podman 6.1.4. The Apple virtualization guest had 1 vCPU and 1 GiB configured. Both runs used the same PostgreSQL and Adminer image IDs, container memory limits, and health gate. The guest was already running when timing began.

| macOS command path | HTTP ready | Guest idle | Guest at readiness | Guest after light load |
| --- | ---: | ---: | ---: | ---: |
| minic | 5.792 s | 397.8 MiB | 478.0 MiB | 421.7 MiB |
| Plain Podman | 3.793 s | 366.8 MiB | 441.7 MiB | 415.2 MiB |

The same guest also ran the Linux CLI with local Podman. Linux peak memory was sampled once per second during startup and the request loop.

| Linux command path | HTTP ready | Idle | Sampled peak | After light load |
| --- | ---: | ---: | ---: | ---: |
| minic | 3.819 s | 406.2 MiB | 456.8 MiB | 443.4 MiB |
| Plain Podman | 3.453 s | 340.0 MiB | 389.6 MiB | 384.1 MiB |

Used memory is estimated as Linux `MemTotal - MemAvailable`. Idle guest memory differed between runs. These are single-run observations with different starting memory levels. Performance claims against Docker require its baseline.

The Linux deployment test in the same 1 GiB guest passed Quadlet startup, 30 HTTP requests, reboot recovery, and PostgreSQL restore into a second volume. Linux reported about 481 MiB available after the request loop.

Use [the benchmark script](scripts/benchmark.sh) for cached and cold runs. Repeat samples on the target host before drawing a performance conclusion.

For the Mac comparison, run each engine separately with matching CPU and guest memory settings and use the same workload image IDs. The script records host-side runtime process RSS at idle and once a second through startup and light load. RSS is summed across recognized helpers, can count shared pages more than once, and can miss memory charged to the hypervisor or kernel. Read it alongside the host memory snapshots and the Podman guest measurements.

A separate cached minic run with the RSS sampler enabled reached HTTP readiness in **5.692 s**. The recognized host runtime processes used **53.0 MiB RSS at idle** and **73.1 MiB at the sampled peak**. These figures describe host processes. The Linux guest has its own memory usage.

## Docker Desktop on Mac

Single-run comparison with each engine running separately and the same Compose workload and container limits. Docker Desktop 4.96.3 reported 12 guest CPUs and 7.75 GiB of guest RAM. The minic guest had 1 vCPU and 1 GiB configured. The image tags matched, and the cached image IDs differed between engines.

| Mac run | HTTP ready | Host runtime idle RSS | Host runtime sampled peak RSS |
| --- | ---: | ---: | ---: |
| minic, cached | 5.692 s | 53.0 MiB | 73.1 MiB |
| Docker Desktop, cached | 2.856 s | 804.7 MiB | 861.0 MiB |
| Docker Desktop, cold images | 99.217 s | 827.9 MiB | 859.2 MiB |

Cold timing includes the image downloads. Every run started with its guest already booted. The process RSS results reflect these configurations and image revisions. A controlled engine comparison still needs matching VM resources, pinned images, repeated runs, and a Docker Engine baseline on Linux.

## Startup profile

On the running 1 GiB Mac guest with cached images, `minic --timing up` reported **5.638 s** for a fresh PostgreSQL volume and app. Waiting for the database health check took **4.096 s**. The 25 Podman calls took **1.992 s** in total, including calls made during that wait. Running `up` again against the healthy stack took **1.384 s**, with **61 ms** spent on the dependency health check. These timings end when `up` returns. The earlier benchmark measures readiness over HTTP.
