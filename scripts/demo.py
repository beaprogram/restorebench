"""Exercise the compiled CLI in a disposable repository."""
import hashlib
import json
import os
from pathlib import Path
import platform
import random
import shutil
from statistics import median
import subprocess
import sys
import tempfile
import time

binary = Path(sys.argv[1] if len(sys.argv) > 1 else "bin/restorebench").absolute()


def file_hash(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def write_bytes(path, mib, seed):
    generator = random.Random(seed)
    with path.open("wb") as stream:
        for _ in range(mib):
            stream.write(generator.randbytes(1024 * 1024))


def full_copy(source, output, expected=None):
    """Copy and hash the bytes without filesystem cloning or application deduplication."""
    output.mkdir()
    manifest = {}
    for entry in sorted(source.iterdir()):
        checksum = hashlib.sha256()
        with entry.open("rb") as src, (output / entry.name).open("wb") as dst:
            while block := src.read(1024 * 1024):
                checksum.update(block)
                dst.write(block)
            dst.flush()
            os.fsync(dst.fileno())
        manifest[entry.name] = checksum.hexdigest()
    if expected is not None:
        assert manifest == expected
    fd = os.open(output, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
    return manifest


def benchmark(root):
    """Measure both engines against fresh copies of the same two-snapshot fixture."""
    values = {name: [] for name in ("deduplicated", "full_copy")}
    for trial in range(3):
        with tempfile.TemporaryDirectory(dir=root) as workspace:
            directory = Path(workspace)
            source, vault = directory / "source", directory / "vault"
            duplicate, measured = source / "copy.bin", {}
            source.mkdir()
            write_bytes(source / "original.bin", 16, 513)
            shutil.copyfile(source / "original.bin", duplicate)

            def command(action, *args):
                return json.loads(subprocess.check_output(
                    [str(binary), action, "--repo", str(vault), *map(str, args)], text=True))

            def record(name, action):
                start = time.perf_counter()
                result = action()
                measured[name] = time.perf_counter() - start
                return result

            def initial_dedup():
                return record("dedup_initial", lambda: command("backup", "--source", source))

            def initial_copy():
                return record("copy_initial", lambda: full_copy(source, directory / "full-first"))

            if trial % 2 == 0:
                initial_dedup()
                initial_copy()
            else:
                initial_copy()
                initial_dedup()

            with duplicate.open("r+b") as stream:
                stream.seek(5 * 1024 * 1024)
                stream.write(random.Random(778).randbytes(1024 * 1024))
            if trial % 2 == 0:
                latest = record("dedup_changed", lambda: command("backup", "--source", source))
                expected = record("copy_changed", lambda: full_copy(source, directory / "full-second"))
            else:
                expected = record("copy_changed", lambda: full_copy(source, directory / "full-second"))
                latest = record("dedup_changed", lambda: command("backup", "--source", source))
            dedup_restore = lambda: command("restore", "--id", latest["id"], "--out", directory / "restored-dedup")
            copy_restore = lambda: full_copy(directory / "full-second", directory / "restored-copy", expected)
            if trial % 2 == 0:
                record("dedup_restore", dedup_restore)
                record("copy_restore", copy_restore)
            else:
                record("copy_restore", copy_restore)
                record("dedup_restore", dedup_restore)
            assert {path.name: file_hash(path) for path in (directory / "restored-dedup").iterdir()} == expected
            chunk_bytes = sum(path.stat().st_size for path in (vault / "objects").glob("*/*") if not path.name.startswith("."))
            full_bytes = sum(path.stat().st_size for label in ("full-first", "full-second") for path in (directory / label).iterdir())
            assert chunk_bytes == 17 * 1024 * 1024 and full_bytes == 64 * 1024 * 1024
            for name, prefix, size in (("deduplicated", "dedup", chunk_bytes), ("full_copy", "copy", full_bytes)):
                values[name].append({
                    "payload_bytes_after_two_snapshots": size,
                    "first_backup_ms": round(measured[prefix + "_initial"] * 1000, 2),
                    "second_backup_ms": round(measured[prefix + "_changed"] * 1000, 2),
                    "verified_restore_mib_per_second": round(32 / measured[prefix + "_restore"], 2),
                })
    return {
        "fixture": "two 32 MiB snapshots, two identical files initially and one changed 1 MiB chunk",
        "trials": 3,
        "medians": {name: {key: median(run[key] for run in tests) for key in tests[0]}
                    for name, tests in values.items()},
        "observations": values,
    }


def demo(root):
    source, vault = root / "source", root / "vault"
    source.mkdir()
    original = source / "original.bin"
    write_bytes(original, 16, 513)
    shutil.copyfile(original, source / "copy.bin")

    def call(command, *args):
        return [str(binary), command, "--repo", str(vault), *map(str, args)]

    def run(command, *args):
        return json.loads(subprocess.check_output(call(command, *args), text=True))

    start = time.perf_counter()
    first = run("backup", "--source", source)
    backup_seconds = time.perf_counter() - start
    assert first["new_bytes"] == 16 * 1024 * 1024
    assert first["source_bytes"] == 32 * 1024 * 1024
    write_bytes(source / "large.bin", 128, 928)
    writer = subprocess.Popen(call("backup", "--source", source), stdout=subprocess.DEVNULL)
    try:
        deadline = time.monotonic() + 20
        while len(list((vault / "objects").glob("*/*"))) < 21:
            if writer.poll() is not None or time.monotonic() > deadline:
                raise AssertionError("backup finished before its process could be interrupted")
            time.sleep(0.002)
        writer.kill()
        assert writer.wait(10) < 0
    finally:
        if writer.poll() is None:
            writer.kill()
            writer.wait(10)

    still_published = run("list")
    assert [item["id"] for item in still_published] == [first["id"]]
    restored = root / "restored"
    start = time.perf_counter()
    run("restore", "--id", first["id"], "--out", restored)
    restore_seconds = time.perf_counter() - start
    assert file_hash(original) == file_hash(restored / "original.bin")
    assert file_hash(source / "copy.bin") == file_hash(restored / "copy.bin")
    second = run("backup", "--source", source)
    assert second["new_bytes"] < 128 * 1024 * 1024
    assert len(run("list")) == 2
    run("verify", "--id", second["id"])
    (next(path for path in (vault / "objects").glob("*/*") if not path.name.startswith("."))).write_bytes(b"corruption")
    bad = root / "corrupt-restore"
    failure = subprocess.run(call("restore", "--id", second["id"], "--out", bad), capture_output=True, text=True)
    assert failure.returncode == 1 and "corrupt chunk" in failure.stderr and not bad.exists()
    return {
        "machine": platform.platform(), "initial_backup_ms": round(1000 * backup_seconds, 2),
        "initial_restore_ms": round(1000 * restore_seconds, 2),
        "initial_source_bytes": first["source_bytes"], "initial_chunk_bytes_written": first["new_bytes"],
        "initial_payload_savings_percent": 50,
        "restore_mib_per_second": round(32 / restore_seconds, 1),
        "visible_snapshots_after_sigkill": len(still_published),
        "snapshots_after_resume": len(run("list")), "resumed_chunk_reuses": second["chunks_reused"],
        "restored_files_verified": 2, "corrupt_restore_published": bad.exists(),
        "corruption_detected": True
    }


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="restorebench-demo-") as directory:
        root = Path(directory)
        recovery = root / "recovery"
        recovery.mkdir()
        result = demo(recovery)
        result["full_copy_comparison"] = benchmark(root)
        print(json.dumps(result, indent=2))
