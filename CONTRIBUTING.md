# Contributing to minic

Contributions are welcome, including issue reports, documentation, compatibility testing, and code.

## Report a problem or propose an improvement

- [Search open and closed issues](https://github.com/Mickyj70/minic/issues) for similar work. Add a reproduction or extra context to an existing issue when it covers your case.
- Use the [issue chooser](https://github.com/Mickyj70/minic/issues/new/choose) to report a bug or propose a feature. For bugs, share the minic and Podman versions, OS and architecture, minimal Compose config, steps to reproduce, and expected versus observed behavior.
- Remove credentials, tokens, private URLs, and sensitive log lines from anything you share. Use a small public example or substitute dummy values when possible.
- Open an issue before making substantial changes to CLI behavior, Compose compatibility, deployment, or storage. For a small fix or docs correction, send a PR directly.

## Build and test

Fork the repository, clone your fork, and create a branch from the current upstream `master`. Use Go 1.25 or later.

```sh
go build -o minic .
go test -race ./...
go vet ./...
```

Format changed Go files with `gofmt`. The unit suite exercises mocked Podman commands. To test against real rootless Podman, run `scripts/integration.sh` after building. It starts disposable containers and uses local ports 18080 and 18081 unless you set `APP_PORT` and `SECOND_APP_PORT`.

For TUI changes, test an empty inventory and a running project in an interactive terminal. Check keyboard controls, health and resource displays, and any changed lifecycle actions. For Linux deployment changes, use a dedicated systemd test host and follow [the deployment test workflow](RELEASING.md).

## Open a pull request

Describe what changed, why it matters, and how you verified it. Link any related issue and use `Fixes #NUMBER` when merging the PR should close it. Include a screenshot or terminal recording when it helps explain a visible change. Keep generated binaries and test credentials out of the diff.
