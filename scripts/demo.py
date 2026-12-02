"""Exercise the compiled CLI in a disposable repository."""
import hashlib
import json
from pathlib import Path
import platform
import random
import shutil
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
        print(json.dumps(demo(Path(directory)), indent=2))
