"""Build a deterministic, checksummed operator-gateway release archive."""

from __future__ import annotations

import gzip
import hashlib
import io
import os
import re
import sys
import tarfile
import tempfile
from pathlib import Path


ROOT = Path(__file__).resolve().parent
RELEASE_FILES = (
    "VERSION",
    "gateway.py",
    "policy.py",
    "merge_gate.py",
    "register_gate.py",
    "send_gate.py",
    "dag_gate.py",
    "intake_gate.py",
    "auto_merge_gate.py",
    "allowlist.json",
    "ao-operator-gateway.service",
    "README.md",
)
VERSION_PATTERN = re.compile(r"[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?\Z")


def release_version() -> str:
    version = (ROOT / "VERSION").read_text(encoding="utf-8").strip()
    if VERSION_PATTERN.fullmatch(version) is None:
        raise ValueError(f"invalid operator-gateway version: {version!r}")
    return version


def build_release(output_dir: Path) -> tuple[Path, Path]:
    version = release_version()
    output_dir.mkdir(parents=True, exist_ok=True)
    archive_path = output_dir / f"ao-operator-gateway-{version}.tar.gz"
    checksum_path = Path(f"{archive_path}.sha256")

    missing = [name for name in RELEASE_FILES if not (ROOT / name).is_file()]
    if missing:
        raise FileNotFoundError(f"release files are missing: {', '.join(missing)}")

    with tempfile.NamedTemporaryFile(dir=output_dir, delete=False) as temporary:
        temporary_path = Path(temporary.name)
    try:
        with temporary_path.open("wb") as raw_archive:
            with gzip.GzipFile(
                fileobj=raw_archive, mode="wb", filename="", mtime=0
            ) as compressed:
                with tarfile.open(fileobj=compressed, mode="w") as archive:
                    for name in RELEASE_FILES:
                        content = (ROOT / name).read_bytes()
                        info = tarfile.TarInfo(name=name)
                        info.size = len(content)
                        info.mode = 0o644
                        info.mtime = 0
                        info.uid = 0
                        info.gid = 0
                        info.uname = ""
                        info.gname = ""
                        archive.addfile(info, io.BytesIO(content))
        os.replace(temporary_path, archive_path)
    finally:
        temporary_path.unlink(missing_ok=True)

    digest = hashlib.sha256(archive_path.read_bytes()).hexdigest()
    checksum_path.write_text(f"{digest}  {archive_path.name}\n", encoding="ascii")
    return archive_path, checksum_path


def main(argv: list[str]) -> int:
    output_dir = Path(argv[1]).expanduser() if len(argv) > 1 else Path("dist")
    archive, checksum = build_release(output_dir)
    print(archive)
    print(checksum)
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
