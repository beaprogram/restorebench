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

## Full-copy comparison

The demo runs three trials against the same two-snapshot fixture. Each snapshot contains 32 MiB. Two files share all chunks in the first snapshot, and the second changes one 1 MiB chunk. The full-copy baseline writes and hashes each file for each snapshot. Both restore paths verify file hashes. Payload sizes exclude metadata, and the recorded wall times include each tool's normal startup and I/O.

| Metric | RestoreBench | Full-copy baseline |
|---|---:|---:|
| Payload after two snapshots | 17 MiB | 64 MiB |
| Median initial backup | 210.30 ms | 25.54 ms |
| Median second backup | 62.92 ms | 26.09 ms |
| Median verified restore | 637.36 MiB/s | 1,261.73 MiB/s |

This fixture saved 73.4% of payload storage. The timing result also shows the extra work involved in chunk storage on this machine. [All three trial measurements](evidence.json)
