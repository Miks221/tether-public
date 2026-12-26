import tempfile
import unittest
from pathlib import Path

from snapshot import export, git


class SnapshotTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.repository = self.root / "source"
        self.repository.mkdir()
        git(self.repository, "init", "-q")
        git(self.repository, "config", "user.name", "Fixture")
        git(self.repository, "config", "user.email", "fixture@example.invalid")
        git(self.repository, "config", "commit.gpgsign", "false")
        git(self.repository, "config", "core.hooksPath", "/dev/null")
        (self.repository / "cmd").mkdir()
        (self.repository / "cmd/main.txt").write_text("private.example.invalid")
        (self.repository / "AGENTS.md").write_text("private instructions")
        git(self.repository, "add", ".")
        git(self.repository, "commit", "-qm", "fixture")
        self.commit = git(self.repository, "rev-parse", "HEAD").decode().strip()

    def test_fixed_snapshot_redaction_and_allowlist(self) -> None:
        (self.repository / "cmd/untracked.txt").write_text("not exported")
        (self.repository / "cmd/main.txt").write_text("working tree")
        output = self.root / "snapshot"
        count = export(self.repository, self.commit, output, {"replace": [["private.example.invalid", "example.invalid"]]})
        self.assertEqual(count, 1)
        self.assertEqual((output / "cmd/main.txt").read_text(), "example.invalid")
        self.assertFalse((output / "AGENTS.md").exists())
        self.assertFalse((output / ".git").exists())

    def test_privacy_gate_leaves_no_output(self) -> None:
        output = self.root / "snapshot"
        with self.assertRaises(ValueError):
            export(self.repository, self.commit, output, {"forbid": ["private.example"]})
        self.assertFalse(output.exists())

    def test_existing_output_refused(self) -> None:
        with self.assertRaises(ValueError):
            export(self.repository, self.commit, self.root, {})

    def test_output_inside_source_refused(self) -> None:
        with self.assertRaises(ValueError):
            export(self.repository, self.commit, self.repository / "output", {})

    def test_symlink_refused(self) -> None:
        (self.repository / "cmd/link").symlink_to("../../outside")
        git(self.repository, "add", ".")
        git(self.repository, "commit", "-qm", "link fixture")
        with self.assertRaises(ValueError):
            export(self.repository, "HEAD", self.root / "snapshot", {})

    def test_submodule_refused(self) -> None:
        git(self.repository, "update-index", "--add", "--cacheinfo", f"160000,{self.commit},cmd/nested")
        git(self.repository, "commit", "-qm", "gitlink fixture")
        with self.assertRaises(ValueError):
            export(self.repository, "HEAD", self.root / "snapshot", {})

    def test_unknown_binary_refused(self) -> None:
        (self.repository / "cmd/opaque.bin").write_bytes(b"\xff\xfe\x00")
        git(self.repository, "add", ".")
        git(self.repository, "commit", "-qm", "binary fixture")
        with self.assertRaises(ValueError):
            export(self.repository, "HEAD", self.root / "snapshot", {})


if __name__ == "__main__":
    unittest.main()
