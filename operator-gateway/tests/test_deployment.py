import io
import hashlib
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))

import deploy  # noqa: E402
import package  # noqa: E402


class FakeSystemd:
    def __init__(self, *, active=False, enabled=False, transient=False):
        self.active = active
        self.enabled = enabled
        self.transient = transient
        self.calls = []
        self.fail_next_restart = False

    def __call__(self, args, **_kwargs):
        self.calls.append(list(args))
        if args[0] == "systemd-analyze":
            return self.result(0)
        if args[:3] == ["systemctl", "--user", "show-environment"]:
            return self.result(0)
        if args[:3] == ["systemctl", "--user", "is-active"]:
            return self.result(0 if self.active else 3, "active" if self.active else "inactive")
        if args[:3] == ["systemctl", "--user", "is-enabled"]:
            return self.result(0 if self.enabled else 1, "enabled" if self.enabled else "disabled")
        if args[:3] == ["systemctl", "--user", "show"]:
            return self.result(0, "yes" if self.transient else "no")
        if args[:3] == ["systemctl", "--user", "daemon-reload"]:
            return self.result(0)
        if args[:3] == ["systemctl", "--user", "enable"]:
            self.enabled = True
            self.active = True
            return self.result(0)
        if args[:3] == ["systemctl", "--user", "restart"]:
            if self.fail_next_restart:
                self.fail_next_restart = False
                return self.result(1, stderr="simulated restart failure")
            self.active = True
            return self.result(0)
        if args[:3] == ["systemctl", "--user", "disable"]:
            self.enabled = False
            self.active = False
            return self.result(0)
        raise AssertionError(f"unexpected command: {args}")

    @staticmethod
    def result(returncode, stdout="", stderr=""):
        return type(
            "Completed",
            (),
            {"returncode": returncode, "stdout": stdout, "stderr": stderr},
        )()


class DeploymentTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.base = Path(self.temporary.name)
        self.output = self.base / "packages"
        self.archive, self.checksum = package.build_release(self.output)

    def manager(self, runner):
        return deploy.GatewayDeployment(
            self.base / "home",
            run=runner,
            listener_check=lambda _timeout: True,
        )

    def test_package_is_deterministic_and_checksum_verifies(self):
        first = self.archive.read_bytes()
        first_checksum = self.checksum.read_text(encoding="ascii")
        second_archive, second_checksum = package.build_release(self.base / "other")
        self.assertEqual(second_archive.read_bytes(), first)
        self.assertEqual(second_checksum.read_text(encoding="ascii"), first_checksum)
        self.assertEqual(hashlib.sha256(first).hexdigest(), first_checksum.split()[0])
        version, files = deploy.read_bundle(self.archive)
        self.assertEqual(version, "1.7.0")
        self.assertEqual(set(files), deploy.RELEASE_FILES)

    def test_install_validates_before_enabling_and_switches_atomically(self):
        runner = FakeSystemd()
        manager = self.manager(runner)
        with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
            release = manager.install(self.archive)

        self.assertEqual(Path(release).name, "1.7.0")
        self.assertEqual(manager.current.readlink(), Path("releases/1.7.0"))
        systemd_verify = next(i for i, call in enumerate(runner.calls) if call[0] == "systemd-analyze")
        enable = next(i for i, call in enumerate(runner.calls) if call[2:4] == ["enable", "--now"])
        self.assertLess(systemd_verify, enable)
        self.assertTrue(manager.unit_path.is_file())

    def test_active_transient_service_is_not_taken_over(self):
        runner = FakeSystemd(active=True, enabled=True, transient=True)
        manager = self.manager(runner)
        with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
            with self.assertRaisesRegex(deploy.DeploymentError, "one-time migration"):
                manager.install(self.archive)
        self.assertFalse(manager.root.exists())
        self.assertFalse(any(call[2:4] == ["restart", deploy.UNIT_NAME] for call in runner.calls))

    def test_unmanaged_persistent_unit_is_not_replaced(self):
        runner = FakeSystemd()
        manager = self.manager(runner)
        manager.unit_dir.mkdir(parents=True)
        manager.unit_path.write_text("[Service]\nExecStart=/custom/gateway\n", encoding="utf-8")

        with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
            with self.assertRaisesRegex(deploy.DeploymentError, "without a managed current release"):
                manager.install(self.archive)

        self.assertIn("/custom/gateway", manager.unit_path.read_text(encoding="utf-8"))
        self.assertFalse(manager.root.exists())

    def test_failed_upgrade_restores_previous_managed_release(self):
        runner = FakeSystemd(active=True, enabled=True)
        manager = self.manager(runner)
        manager.releases.mkdir(parents=True)
        previous = manager.releases / "0.9.0"
        previous.mkdir()
        for name in deploy.RELEASE_FILES:
            content = (COMPONENT_DIR / name).read_bytes()
            if name == "VERSION":
                content = b"0.9.0\n"
            (previous / name).write_bytes(content)
        manager.current.symlink_to("releases/0.9.0")
        manager.unit_dir.mkdir(parents=True)
        manager.unit_path.write_bytes((COMPONENT_DIR / deploy.UNIT_FILE).read_bytes())
        runner.fail_next_restart = True

        with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
            with self.assertRaisesRegex(deploy.DeploymentError, "previous release was restored"):
                manager.install(self.archive)

        self.assertEqual(manager.current.readlink(), Path("releases/0.9.0"))
        self.assertEqual(manager.unit_path.read_bytes(), (COMPONENT_DIR / deploy.UNIT_FILE).read_bytes())
        self.assertTrue(runner.active)

    def test_rollback_activates_an_installed_version(self):
        runner = FakeSystemd(active=True, enabled=True)
        manager = self.manager(runner)
        manager.releases.mkdir(parents=True)
        for version in ("0.9.0", "1.3.0"):
            release = manager.releases / version
            release.mkdir()
            for name in deploy.RELEASE_FILES:
                content = (COMPONENT_DIR / name).read_bytes()
                if name == "VERSION":
                    content = f"{version}\n".encode("ascii")
                (release / name).write_bytes(content)
        manager.current.symlink_to("releases/1.3.0")
        manager.unit_dir.mkdir(parents=True)
        manager.unit_path.write_bytes((COMPONENT_DIR / deploy.UNIT_FILE).read_bytes())

        with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
            result = manager.rollback("0.9.0")

        self.assertEqual(Path(result).name, "0.9.0")
        self.assertEqual(manager.current.readlink(), Path("releases/0.9.0"))
        self.assertIn(["systemctl", "--user", "restart", deploy.UNIT_NAME], runner.calls)

    def test_bundle_rejects_unexpected_archive_entries(self):
        archive_path = self.output / "ao-operator-gateway-1.7.0.tar.gz"
        with tarfile.open(archive_path, mode="w:gz") as archive:
            for name in deploy.RELEASE_FILES:
                content = (COMPONENT_DIR / name).read_bytes()
                info = tarfile.TarInfo(name)
                info.size = len(content)
                archive.addfile(info, io.BytesIO(content))
            extra = tarfile.TarInfo("../unexpected")
            extra.size = 1
            archive.addfile(extra, io.BytesIO(b"x"))
        digest = hashlib.sha256(archive_path.read_bytes()).hexdigest()
        Path(f"{archive_path}.sha256").write_text(
            f"{digest}  {archive_path.name}\n", encoding="ascii"
        )

        with self.assertRaisesRegex(deploy.DeploymentError, "exactly the reviewed files"):
            deploy.read_bundle(archive_path)

    def _seed_release(self, manager, version, file_set):
        manager.releases.mkdir(parents=True, exist_ok=True)
        release = manager.releases / version
        release.mkdir()
        for name in file_set:
            content = (COMPONENT_DIR / name).read_bytes()
            if name == "VERSION":
                content = f"{version}\n".encode("ascii")
            (release / name).write_bytes(content)
        if manager.current.is_symlink():
            manager.current.unlink()
        manager.current.symlink_to(f"releases/{version}")
        manager.unit_dir.mkdir(parents=True, exist_ok=True)
        manager.unit_path.write_bytes((COMPONENT_DIR / deploy.UNIT_FILE).read_bytes())
        return release

    def test_upgrade_and_rollback_support_legacy_layouts(self):
        legacy_sets = (
            ("1.1.0", deploy._BASE_RELEASE_FILES),
            ("1.2.0", deploy._BASE_RELEASE_FILES | {"merge_gate.py"}),
            ("1.3.1", deploy._BASE_RELEASE_FILES | {"merge_gate.py", "register_gate.py"}),
            ("1.4.0", deploy._BASE_RELEASE_FILES | {"merge_gate.py", "register_gate.py", "send_gate.py"}),
            ("1.6.1", deploy.RELEASE_FILES - {"auto_merge_gate.py"}),
        )
        for old_version, file_set in legacy_sets:
            with self.subTest(old_version=old_version):
                home = self.base / f"home-{old_version}"
                runner = FakeSystemd(active=True, enabled=True)
                manager = deploy.GatewayDeployment(
                    home, run=runner, listener_check=lambda _timeout: True
                )
                self._seed_release(manager, old_version, file_set)
                with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
                    installed = manager.install(self.archive)
                self.assertEqual(Path(installed).name, "1.7.0")
                self.assertEqual(manager.current.readlink(), Path("releases/1.7.0"))

                with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
                    rolled = manager.rollback(old_version)
                self.assertEqual(Path(rolled).name, old_version)
                self.assertEqual(manager.current.readlink(), Path(f"releases/{old_version}"))

    def test_upgrade_rejects_incomplete_or_unexpected_managed_release_layout(self):
        for label, mutate in (
            ("missing_policy", lambda d: (d / "policy.py").unlink()),
            ("unexpected_file", lambda d: (d / "extra.py").write_text("x = 1\n", encoding="utf-8")),
        ):
            with self.subTest(case=label):
                home = self.base / f"bad-{label}"
                runner = FakeSystemd(active=True, enabled=True)
                manager = deploy.GatewayDeployment(
                    home, run=runner, listener_check=lambda _timeout: True
                )
                release = self._seed_release(manager, "1.1.0", deploy._BASE_RELEASE_FILES)
                mutate(release)
                with patch("deploy.shutil.which", return_value="/usr/bin/fake"):
                    with self.assertRaisesRegex(deploy.DeploymentError, "supported release layout"):
                        manager.install(self.archive)


if __name__ == "__main__":
    unittest.main()
