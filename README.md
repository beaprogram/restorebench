# RestoreBench

RestoreBench backs up a directory into a content-addressed chunk store, publishes its manifest in SQLite, and verifies bytes during a restore.

## Try it locally

With Go installed on macOS or Linux, build and run the disposable demonstration from the repository root.

```sh
mkdir -p bin && go build -o bin/restorebench . && python3 scripts/demo.py bin/restorebench
```

The demo creates its own synthetic files and temporary store. It writes a baseline, kills a second backup with SIGKILL after chunks arrive, restores the original, retries the backup, and tests that a corrupted chunk prevents publication of a restore.

## Commands

```sh
bin/restorebench backup --repo ./vault --source ./sample
bin/restorebench list --repo ./vault
bin/restorebench verify --repo ./vault --id SNAPSHOT_ID
bin/restorebench restore --repo ./vault --id SNAPSHOT_ID --out ./restored
```

The repository and source must be separate directory trees. Restore publishes into a new directory. The current format covers regular files, directories, and POSIX permission bits. A quiescent source provides the intended snapshot semantics. The backup checks file identity, size, and timestamp across each read. Abrupt interruption can leave unreferenced verified chunks available on the next run.

## Commit boundaries

Fixed-size chunks are hashed with SHA-256, written to a temporary file, synced, and moved into the chunk store. SQLite publishes a manifest only after every referenced chunk has been written or verified. Identical manifests share an ID. A restore reads and hashes each chunk and verifies each reconstructed file. It stages output alongside the destination and uses the platform's no-replace directory rename to publish. A corrupt or interrupted restore leaves its final destination absent.

[Measured local demonstration](evidence.json)
