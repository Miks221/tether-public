import argparse
import io
import json
import subprocess
import tarfile
from pathlib import Path, PurePosixPath

ROOTS = {"cmd", "internal", "pkg", "web", "install", "console", "ios"}
FILES = {"go.mod", "go.sum"}
BINARY_SUFFIXES = {".png", ".woff2"}


def git(repository: Path, *arguments: str) -> bytes:
    return subprocess.check_output(["git", "-C", str(repository), *arguments])


def export(repository: Path, commit: str, output: Path, policy: dict) -> int:
    repository = repository.resolve()
    output = output.absolute()
    if output.exists() or output.is_symlink():
        raise ValueError("output must not exist")
    if repository == output or repository in output.resolve().parents:
        raise ValueError("output must be outside the source repository")
    revision = git(repository, "rev-parse", "--verify", f"{commit}^{{commit}}").decode().strip()
    replacements = policy.get("replace", [])
    for pair in replacements:
        if not isinstance(pair, list) or len(pair) != 2 or not all(isinstance(value, str) for value in pair) or not pair[0]:
            raise ValueError("invalid replacement policy")
    records = git(repository, "ls-tree", "-rz", "--full-tree", revision).split(b"\0")
    accepted = set()
    for record in filter(None, records):
        metadata, raw_path = record.split(b"\t", 1)
        mode, kind, _ = metadata.split()
        name = raw_path.decode("utf-8")
        relative = PurePosixPath(name)
        if relative.is_absolute() or ".." in relative.parts or "\\" in name:
            raise ValueError("unsafe source path")
        if mode not in {b"100644", b"100755"} or kind != b"blob":
            raise ValueError("source contains a link, submodule or nonregular file")
        if name in FILES or relative.parts[0] in ROOTS:
            accepted.add(name)
    prepared = []
    with tarfile.open(fileobj=io.BytesIO(git(repository, "archive", "--format=tar", revision))) as archive:
        for member in archive:
            if member.isdir():
                continue
            if not member.isfile():
                raise ValueError("archive contains a nonregular file")
            if member.name not in accepted:
                continue
            data = archive.extractfile(member).read()
            try:
                content = data.decode("utf-8")
            except UnicodeDecodeError:
                if PurePosixPath(member.name).suffix not in BINARY_SUFFIXES:
                    raise ValueError(f"unreviewed binary: {member.name}") from None
            else:
                for before, after in replacements:
                    content = content.replace(before, after)
                data = content.encode("utf-8")
            for forbidden in policy.get("forbid", []):
                if forbidden.lower().encode() in data.lower() or forbidden.lower() in member.name.lower():
                    raise ValueError(f"privacy gate failed: {member.name}")
            prepared.append((member.name, data, member.mode & 0o777))
    if {name for name, _, _ in prepared} != accepted:
        raise ValueError("archive does not contain every accepted tracked file")
    output.mkdir(parents=True)
    for name, data, mode in prepared:
        destination = output / name
        destination.parent.mkdir(parents=True, exist_ok=True)
        destination.write_bytes(data)
        destination.chmod(mode)
    return len(prepared)


def main() -> None:
    parser = argparse.ArgumentParser(description="Export one tracked release snapshot with an external privacy policy")
    parser.add_argument("repository", type=Path)
    parser.add_argument("commit")
    parser.add_argument("output", type=Path)
    parser.add_argument("--policy", type=Path, required=True)
    arguments = parser.parse_args()
    try:
        count = export(arguments.repository, arguments.commit, arguments.output, json.loads(arguments.policy.read_text()))
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        parser.exit(1, f"snapshot: {error}\n")
    print(f"Exported {count} files; review and scan before publishing")


if __name__ == "__main__":
    main()
