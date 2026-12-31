"""Install or roll back an AO operator-gateway release on Linux/systemd."""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tarfile
import tempfile
import time
from pathlib import Path
from typing import Callable


UNIT_NAME = "ao-operator-gateway.service"
UNIT_FILE = "ao-operator-gateway.service"
_BASE_RELEASE_FILES = frozenset({
    "VERSION",
    "gateway.py",
    "policy.py",
    "allowlist.json",
    UNIT_FILE,
    "README.md",
})
RELEASE_FILES = {
    *_BASE_RELEASE_FILES,
    "merge_gate.py",
    "register_gate.py",
    "send_gate.py",
    "dag_gate.py",
    "intake_gate.py",
    "auto_merge_gate.py",
}
# Accepted file sets for already-installed releases during upgrade or rollback:
# 1.1.0 and earlier (read-only), 1.2.0 (+ merge_gate.py), 1.3.x (+ register_gate.py),
# 1.4.x (+ send_gate.py), 1.5.x (+ dag_gate.py), 1.6.x (+ intake_gate.py), and
# 1.7.0+ (+ auto_merge_gate.py).
COMPATIBLE_RELEASE_FILE_SETS = (
    _BASE_RELEASE_FILES,
    _BASE_RELEASE_FILES | {"merge_gate.py"},
    _BASE_RELEASE_FILES | {"merge_gate.py", "register_gate.py"},
    _BASE_RELEASE_FILES | {"merge_gate.py", "register_gate.py", "send_gate.py"},
    _BASE_RELEASE_FILES | {"merge_gate.py", "register_gate.py", "send_gate.py", "dag_gate.py"},
    _BASE_RELEASE_FILES
    | {"merge_gate.py", "register_gate.py", "send_gate.py", "dag_gate.py", "intake_gate.py"},
    frozenset(RELEASE_FILES),
)
VERSION_PATTERN = re.compile(r"[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?\Z")
MAX_MEMBER_BYTES = 256 * 1024
MAX_ARCHIVE_BYTES = 2 * 1024 * 1024


class DeploymentError(RuntimeError):
    pass


def validate_release_files(
    files: dict[str, bytes],
    *,
    expected_files: set[str] | frozenset[str] | None = None,
) -> str:
    expected = RELEASE_FILES if expected_files is None else expected_files
    if set(files) != expected:
        missing = sorted(expected - set(files))
        extra = sorted(set(files) - expected)
        raise DeploymentError(f"release contents mismatch; missing={missing}, extra={extra}")

    try:
        version = files["VERSION"].decode("ascii").strip()
        if VERSION_PATTERN.fullmatch(version) is None:
            raise ValueError("version is not semantic x.y.z")
        for name in sorted(expected):
            if name.endswith(".py"):
                compile(files[name].decode("utf-8"), name, "exec")
        policy = json.loads(files["allowlist.json"].decode("utf-8"))
        if policy.get("version") != 1:
            raise ValueError("unsupported route-policy version")
        if set(policy) != {"version", "exact", "patterns"}:
            raise ValueError("unexpected route-policy fields")
        if set(policy["exact"]) != {"GET"}:
            raise ValueError("only the explicit GET route set is supported")
        if not isinstance(policy["exact"]["GET"], list) or not all(
            isinstance(path, str) for path in policy["exact"]["GET"]
        ):
            raise ValueError("invalid exact GET routes")
        for route in policy["patterns"]:
            if set(route) != {"method", "path"} or route["method"] != "GET":
                raise ValueError("only explicit GET path patterns are supported")
            re.compile(route["path"])
    except (UnicodeDecodeError, json.JSONDecodeError, KeyError, TypeError, ValueError) as exc:
        raise DeploymentError(f"release validation failed: {exc}") from exc
    return version


def read_bundle(archive_path: Path) -> tuple[str, dict[str, bytes]]:
    if not archive_path.is_file():
        raise DeploymentError(f"release archive does not exist: {archive_path}")
    if archive_path.stat().st_size > MAX_ARCHIVE_BYTES:
        raise DeploymentError("release archive exceeds the size limit")

    checksum_path = Path(f"{archive_path}.sha256")
    try:
        checksum_fields = checksum_path.read_text(encoding="ascii").split()
    except OSError as exc:
        raise DeploymentError(f"release checksum file is unavailable: {checksum_path}") from exc
    if len(checksum_fields) != 2 or checksum_fields[1] != archive_path.name:
        raise DeploymentError("release checksum file has an unexpected format or filename")
    expected_digest = checksum_fields[0]
    actual_digest = hashlib.sha256(archive_path.read_bytes()).hexdigest()
    if not re.fullmatch(r"[0-9a-f]{64}", expected_digest) or actual_digest != expected_digest:
        raise DeploymentError("release archive SHA-256 does not match its sidecar")

    files: dict[str, bytes] = {}
    try:
        with tarfile.open(archive_path, mode="r|gz") as archive:
            member_count = 0
            for member in archive:
                member_count += 1
                if member_count > len(RELEASE_FILES):
                    raise DeploymentError("release archive must contain exactly the reviewed files")
                if member.name not in RELEASE_FILES or not member.isfile():
                    raise DeploymentError(f"unexpected release archive entry: {member.name!r}")
                if member.size < 0 or member.size > MAX_MEMBER_BYTES:
                    raise DeploymentError(f"release file size is invalid: {member.name}")
                if member.name in files:
                    raise DeploymentError(f"duplicate release archive entry: {member.name}")
                stream = archive.extractfile(member)
                if stream is None:
                    raise DeploymentError(f"release file cannot be read: {member.name}")
                with stream:
                    files[member.name] = stream.read(MAX_MEMBER_BYTES + 1)
                if len(files[member.name]) != member.size:
                    raise DeploymentError(f"release file is truncated: {member.name}")
            if member_count != len(RELEASE_FILES):
                raise DeploymentError("release archive must contain exactly the reviewed files")
    except (OSError, tarfile.TarError) as exc:
        raise DeploymentError(f"release archive cannot be read: {exc}") from exc

    version = validate_release_files(files)
    expected_name = f"ao-operator-gateway-{version}.tar.gz"
    if archive_path.name != expected_name:
        raise DeploymentError(f"release filename must be {expected_name}")
    return version, files


class GatewayDeployment:
    def __init__(
        self,
        home: Path | None = None,
        *,
        run: Callable = subprocess.run,
        listener_check: Callable[[float], bool] | None = None,
    ) -> None:
        self.home = (home or Path.home()).resolve()
        self.root = self.home / ".local/lib/ao-operator-gateway"
        self.releases = self.root / "releases"
        self.current = self.root / "current"
        self.unit_dir = self.home / ".config/systemd/user"
        self.unit_path = self.unit_dir / UNIT_NAME
        self.run = run
        self.listener_check = listener_check or self.wait_for_listener

    def _command(self, args: list[str], *, check: bool = True):
        try:
            result = self.run(args, capture_output=True, text=True, check=False)
        except OSError as exc:
            raise DeploymentError(f"could not run {args[0]}: {exc}") from exc
        if check and result.returncode != 0:
            detail = (result.stderr or result.stdout or "").strip()
            raise DeploymentError(f"{' '.join(args)} failed: {detail}")
        return result

    def _service_active(self) -> bool:
        result = self._command(["systemctl", "--user", "is-active", UNIT_NAME], check=False)
        return result.returncode == 0 and result.stdout.strip() == "active"

    def _service_enabled(self) -> bool:
        result = self._command(["systemctl", "--user", "is-enabled", UNIT_NAME], check=False)
        return result.returncode == 0 and result.stdout.strip() == "enabled"

    def _service_transient(self) -> bool:
        result = self._command(
            ["systemctl", "--user", "show", "--property=Transient", "--value", UNIT_NAME],
            check=False,
        )
        return result.returncode == 0 and result.stdout.strip() == "yes"

    def _preflight_systemd(self, unit_bytes: bytes) -> tuple[bool, bool]:
        if shutil.which("systemctl") is None or shutil.which("systemd-analyze") is None:
            raise DeploymentError("systemctl and systemd-analyze are required")
        with tempfile.NamedTemporaryFile(prefix="ao-operator-gateway-", suffix=".service") as unit:
            unit.write(unit_bytes)
            unit.flush()
            self._command(["systemd-analyze", "verify", unit.name])
        self._command(["systemctl", "--user", "show-environment"])
        active = self._service_active()
        if active and self._service_transient():
            raise DeploymentError(
                "the existing gateway service is transient; complete the one-time migration "
                "steps in operator-gateway/README.md before installing"
            )
        return active, self._service_enabled()

    def _write_release(self, version: str, files: dict[str, bytes]) -> Path:
        if self.root.is_symlink() or self.releases.is_symlink():
            raise DeploymentError("refusing to install through a symlinked release directory")
        self.releases.mkdir(parents=True, exist_ok=True)
        destination = self.releases / version
        if destination.exists() or destination.is_symlink():
            raise DeploymentError(f"release already exists: {version}")
        stage = Path(tempfile.mkdtemp(prefix=".staging-", dir=self.releases))
        try:
            for name, content in files.items():
                target = stage / name
                target.write_bytes(content)
                target.chmod(0o644)
            os.replace(stage, destination)
        except Exception:
            shutil.rmtree(stage, ignore_errors=True)
            raise
        return destination

    @staticmethod
    def _replace_current(current: Path, target: str | None) -> None:
        if os.path.lexists(current) and not current.is_symlink():
            raise DeploymentError(f"refusing to replace non-symlink current path: {current}")
        temporary = current.with_name(f".current-{os.getpid()}")
        if os.path.lexists(temporary):
            temporary.unlink()
        if target is not None:
            temporary.symlink_to(target)
            os.replace(temporary, current)
        elif os.path.lexists(current):
            current.unlink()

    def _write_unit(self, content: bytes) -> None:
        self.unit_dir.mkdir(parents=True, exist_ok=True)
        temporary_unit = self.unit_path.with_name(f".{UNIT_NAME}.{os.getpid()}")
        temporary_unit.write_bytes(content)
        temporary_unit.chmod(0o644)
        os.replace(temporary_unit, self.unit_path)

    def _read_installed_release_files(
        self, release_dir: Path, label: str
    ) -> tuple[dict[str, bytes], set[str] | frozenset[str]]:
        actual_names = {entry.name for entry in release_dir.iterdir()}
        expected_files = next(
            (file_set for file_set in COMPATIBLE_RELEASE_FILE_SETS if actual_names == file_set),
            None,
        )
        if expected_files is None:
            raise DeploymentError(f"{label} does not match a supported release layout")
        files = {}
        for name in sorted(expected_files):
            path = release_dir / name
            if path.is_symlink() or not path.is_file():
                raise DeploymentError(f"{label} is missing a regular {name} file")
            files[name] = path.read_bytes()
        return files, expected_files

    def _validate_managed_state(self, old_target: str | None, old_unit: bytes | None) -> None:
        if old_target is None:
            if old_unit is not None:
                raise DeploymentError(
                    "a persistent gateway unit exists without a managed current release; "
                    "inspect it before replacing"
                )
            return

        prefix = "releases/"
        version = old_target[len(prefix) :] if old_target.startswith(prefix) else ""
        if VERSION_PATTERN.fullmatch(version) is None or old_target != f"{prefix}{version}":
            raise DeploymentError("current does not point to a versioned managed release")
        release_dir = self.releases / version
        if not release_dir.is_dir() or release_dir.is_symlink():
            raise DeploymentError("current points to an unavailable managed release")
        files, expected_files = self._read_installed_release_files(
            release_dir, "managed current release"
        )
        if validate_release_files(files, expected_files=expected_files) != version:
            raise DeploymentError("managed current release version does not match its directory")
        if old_unit is not None and old_unit != files[UNIT_FILE]:
            raise DeploymentError("persistent gateway unit differs from the managed release")

    def _activate(self, *, active_before: bool) -> None:
        self._command(["systemctl", "--user", "daemon-reload"])
        if active_before:
            self._command(["systemctl", "--user", "restart", UNIT_NAME])
        else:
            self._command(["systemctl", "--user", "enable", "--now", UNIT_NAME])
        result = self._command(["systemctl", "--user", "is-active", UNIT_NAME], check=False)
        if result.returncode != 0 or result.stdout.strip() != "active":
            raise DeploymentError("gateway systemd service did not become active")
        if not self.listener_check(10.0):
            raise DeploymentError("gateway did not bind 127.0.0.1:3311 after activation")

    @staticmethod
    def wait_for_listener(timeout: float) -> bool:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            try:
                with socket.create_connection(("127.0.0.1", 3311), timeout=0.5):
                    return True
            except OSError:
                time.sleep(0.1)
        return False

    def _restore(
        self,
        *,
        old_target: str | None,
        old_unit: bytes | None,
        active_before: bool,
        enabled_before: bool,
    ) -> None:
        self._replace_current(self.current, old_target)
        if old_unit is None:
            self.unit_path.unlink(missing_ok=True)
        else:
            temporary_unit = self.unit_path.with_name(f".{UNIT_NAME}.{os.getpid()}")
            temporary_unit.write_bytes(old_unit)
            temporary_unit.chmod(0o644)
            os.replace(temporary_unit, self.unit_path)
        self._command(["systemctl", "--user", "daemon-reload"])
        if active_before:
            self._command(["systemctl", "--user", "restart", UNIT_NAME])
        elif enabled_before:
            self._command(["systemctl", "--user", "enable", "--now", UNIT_NAME])
        else:
            self._command(["systemctl", "--user", "disable", "--now", UNIT_NAME], check=False)

    def install(self, archive_path: Path) -> str:
        version, files = read_bundle(archive_path)
        active_before, enabled_before = self._preflight_systemd(files[UNIT_FILE])
        if os.path.lexists(self.current) and not self.current.is_symlink():
            raise DeploymentError(f"refusing to replace non-symlink current path: {self.current}")
        old_target = os.readlink(self.current) if self.current.is_symlink() else None
        if self.unit_path.is_symlink():
            raise DeploymentError(f"refusing to replace symlinked unit file: {self.unit_path}")
        old_unit = self.unit_path.read_bytes() if self.unit_path.is_file() else None
        self._validate_managed_state(old_target, old_unit)
        release_dir = self._write_release(version, files)

        try:
            self._write_unit(files[UNIT_FILE])
            self._replace_current(self.current, f"releases/{version}")
            self._activate(active_before=active_before)
        except Exception as exc:
            try:
                self._restore(
                    old_target=old_target,
                    old_unit=old_unit,
                    active_before=active_before,
                    enabled_before=enabled_before,
                )
            except Exception as rollback_exc:
                raise DeploymentError(
                    f"activation failed ({exc}); automatic rollback also failed ({rollback_exc})"
                ) from exc
            raise DeploymentError(f"activation failed and the previous release was restored: {exc}") from exc
        return str(release_dir)

    def rollback(self, version: str) -> str:
        if VERSION_PATTERN.fullmatch(version) is None:
            raise DeploymentError(f"invalid release version: {version!r}")
        release_dir = self.releases / version
        if not release_dir.is_dir() or release_dir.is_symlink():
            raise DeploymentError(f"installed release is unavailable: {version}")
        files, expected_files = self._read_installed_release_files(
            release_dir, "installed release"
        )
        release_version = validate_release_files(files, expected_files=expected_files)
        if release_version != version:
            raise DeploymentError(
                f"release directory version mismatch: requested {version}, contains {release_version}"
            )
        active_before, enabled_before = self._preflight_systemd(files[UNIT_FILE])
        if os.path.lexists(self.current) and not self.current.is_symlink():
            raise DeploymentError(f"refusing to replace non-symlink current path: {self.current}")
        old_target = os.readlink(self.current) if self.current.is_symlink() else None
        if self.unit_path.is_symlink():
            raise DeploymentError(f"refusing to replace symlinked unit file: {self.unit_path}")
        old_unit = self.unit_path.read_bytes() if self.unit_path.is_file() else None
        self._validate_managed_state(old_target, old_unit)

        try:
            self._write_unit(files[UNIT_FILE])
            self._replace_current(self.current, f"releases/{version}")
            self._activate(active_before=active_before)
        except Exception as exc:
            try:
                self._restore(
                    old_target=old_target,
                    old_unit=old_unit,
                    active_before=active_before,
                    enabled_before=enabled_before,
                )
            except Exception as rollback_exc:
                raise DeploymentError(
                    f"rollback activation failed ({exc}); restoring the previous release also failed ({rollback_exc})"
                ) from exc
            raise DeploymentError(f"rollback failed and the previous release was restored: {exc}") from exc
        return str(release_dir)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="command", required=True)
    install_parser = subparsers.add_parser("install", help="install or upgrade a checked release bundle")
    install_parser.add_argument("archive", type=Path)
    rollback_parser = subparsers.add_parser("rollback", help="activate an installed prior version")
    rollback_parser.add_argument("version")
    args = parser.parse_args(argv[1:])

    deployment = GatewayDeployment()
    try:
        if args.command == "install":
            release = deployment.install(args.archive.expanduser().resolve())
            print(f"Installed and activated {release}")
        else:
            release = deployment.rollback(args.version)
            print(f"Rolled back to {release}")
    except DeploymentError as exc:
        print(f"ao-operator-gateway: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
