# Maintainer release and validation

1. Run CI and verify the sample on Apple Silicon and Linux. Use `TEST_VM_RESTART=1 scripts/integration.sh` on a dedicated Mac VM to verify live-container stop protection, restart, and volume persistence.
2. On a dedicated Linux VM, run `scripts/deploy-test.sh prepare ~/minic-test`, reboot, then run `scripts/deploy-test.sh verify ~/minic-test` to check startup and database restore.
3. Tag the tested commit. The Release workflow builds macOS ARM64 and Linux AMD64/ARM64 archives, verifies their hashes, and opens a draft. Review the archives and checksums before publishing.
4. Generate the Homebrew formula with `scripts/homebrew-formula.sh VERSION SHA256SUMS`. Update the [Homebrew tap](https://github.com/Mickyj70/homebrew-minic) and verify the published install. Copy the packaged Compose example to a stable path before running it.

For a local release build, run `scripts/release.sh VERSION`. Set `GPG_KEY_ID` to sign the checksum file when a release signing key is available. Verify the signature with the public key, then run `shasum -a 256 -c SHA256SUMS` in the release directory.

## Benchmarks

Use a dedicated machine for `scripts/benchmark.sh minic cached OUT_DIR`. Repeat for `podman` and `docker` with matching image IDs and comparable guest and container limits. Run the `cold` variant from a clean runtime. Time VM boot separately on Mac. The script captures HTTP readiness, memory snapshots, and sampled runtime RSS. See [BENCHMARKS.md](BENCHMARKS.md) for measurement caveats.

## PostgreSQL backup smoke test

Use dedicated test containers. Store the dump on a separate disk or host and stop app writes to the destination while restoring.

```sh
umask 077
podman exec SOURCE_DB_CONTAINER pg_dump -U minic -d minic -Fc > /separate-backups/minic.dump
podman exec -i FRESH_DB_CONTAINER pg_restore --exit-on-error -U minic -d minic < /separate-backups/minic.dump
```
