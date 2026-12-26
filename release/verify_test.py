import base64
import hashlib
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from verify import PLATFORMS, verify, verify_binaries


class ReleaseTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.directory = self.root / "release"
        self.directory.mkdir()
        self.openssl = os.environ.get("OPENSSL", "openssl")
        subprocess.run([self.openssl, "genpkey", "-algorithm", "ED25519", "-out", str(self.root / "key.pem")], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        public = subprocess.check_output([self.openssl, "pkey", "-in", str(self.root / "key.pem"), "-pubout", "-outform", "DER"], stderr=subprocess.DEVNULL)
        self.key = base64.b64encode(public[-32:]).decode()
        self.expected = {"version": "fixture", "serial": 1, "channel": "https://example.invalid/"}
        files = {}
        for platform in PLATFORMS:
            name = "tether-" + platform + (".exe" if platform.startswith("windows-") else "")
            data = ("synthetic " + platform).encode()
            (self.directory / name).write_bytes(data)
            files[platform] = {"name": name, "size": len(data), "sha256": hashlib.sha256(data).hexdigest()}
        manifest = {"schema": 1, "product": "tether", "version": "fixture", "serial": 1, "files": files}
        (self.directory / "manifest.json").write_text(json.dumps(manifest))
        subprocess.run([self.openssl, "pkeyutl", "-sign", "-inkey", str(self.root / "key.pem"), "-rawin", "-in", str(self.directory / "manifest.json"), "-out", str(self.root / "sig")], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        (self.directory / "manifest.json.sig").write_text(base64.b64encode((self.root / "sig").read_bytes()).decode())
        metadata = {"version": "fixture", "serial": 1, "source_commit": "fixture-commit", "publisher_keys": self.key, "update_url": self.expected["channel"]}
        (self.directory / "build-info.json").write_text(json.dumps(metadata))

    def test_signed_release(self) -> None:
        verify(self.directory, self.key, self.expected, "fixture-commit")

    def test_modified_binary_rejected(self) -> None:
        (self.directory / "tether-linux-arm64").write_bytes(b"corrupt")
        with self.assertRaises(ValueError):
            verify(self.directory, self.key, self.expected, "fixture-commit")

    def test_modified_manifest_rejected(self) -> None:
        with (self.directory / "manifest.json").open("a") as stream:
            stream.write(" ")
        with self.assertRaises(subprocess.CalledProcessError):
            verify(self.directory, self.key, self.expected, "fixture-commit")

    def test_source_mismatch_rejected(self) -> None:
        with self.assertRaises(ValueError):
            verify(self.directory, self.key, self.expected, "other-commit")


class BinaryMetadataTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.directory = Path(self.temporary.name)
        self.expected = {"version": "fixture", "serial": 1, "channel": "https://example.invalid/", "repository": "example/tether"}
        self.key = base64.b64encode(b"f" * 32).decode()
        self.target_override = None
        content = b"\x00".join(value.encode() for value in ("fixture", "1", self.key, self.expected["channel"])) + b"\x00"
        for target in PLATFORMS:
            name = "tether-" + target + (".exe" if target.startswith("windows-") else "")
            (self.directory / name).write_bytes(content)

    def command_output(self, arguments: list, **kwargs: object) -> str:
        if arguments[0] == "go":
            target = Path(arguments[-1]).name.removeprefix("tether-").removesuffix(".exe")
            system, architecture = (self.target_override or target).split("-")
            return f"fixture: go1.26.10\n\tpath\tgithub.com/example/tether/cmd/tether\n\tbuild\tGOOS={system}\n\tbuild\tGOARCH={architecture}\n\tbuild\t-trimpath=true\n\tbuild\tCGO_ENABLED=0\n"
        return json.dumps({"version": "fixture", "serial": 1})

    def test_trimpath_metadata_without_linker_flags(self) -> None:
        with patch("verify.subprocess.check_output", side_effect=self.command_output):
            verify_binaries(self.directory, self.expected, self.key)

    def test_missing_configuration_marker_rejected(self) -> None:
        (self.directory / "tether-linux-arm64").write_bytes(b"not a release")
        with patch("verify.subprocess.check_output", side_effect=self.command_output), self.assertRaises(ValueError):
            verify_binaries(self.directory, self.expected, self.key)

    def test_wrong_platform_rejected(self) -> None:
        self.target_override = "windows-amd64"
        with patch("verify.subprocess.check_output", side_effect=self.command_output), self.assertRaises(ValueError):
            verify_binaries(self.directory, self.expected, self.key)


if __name__ == "__main__":
    unittest.main()
