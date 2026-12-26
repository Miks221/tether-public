import argparse
import base64
import hashlib
import json
import os
import platform
import shlex
import subprocess
import tarfile
import tempfile
import zipfile
from pathlib import Path

PLATFORMS = ("darwin-arm64", "darwin-amd64", "linux-arm64", "linux-amd64", "windows-amd64")


def digest(path: Path) -> str:
    result = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            result.update(chunk)
    return result.hexdigest()


def verify(directory: Path, public_key: str, expected: dict, commit: str) -> None:
    key = base64.b64decode(public_key, validate=True)
    if len(key) != 32:
        raise ValueError("publisher key must contain 32 bytes")
    raw = (directory / "manifest.json").read_bytes()
    signature = base64.b64decode((directory / "manifest.json.sig").read_text().strip(), validate=True)
    with tempfile.TemporaryDirectory(prefix="tether-public-verify-") as temporary:
        temporary = Path(temporary)
        (temporary / "public.der").write_bytes(bytes.fromhex("302a300506032b6570032100") + key)
        (temporary / "signature").write_bytes(signature)
        subprocess.run([
            os.environ.get("OPENSSL", "openssl"), "pkeyutl", "-verify", "-pubin", "-keyform", "DER",
            "-inkey", str(temporary / "public.der"), "-rawin", "-in", str(directory / "manifest.json"),
            "-sigfile", str(temporary / "signature"),
        ], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    manifest = json.loads(raw)
    if manifest.get("schema") != 1 or manifest.get("product") != "tether":
        raise ValueError("unexpected manifest product or schema")
    if manifest.get("version") != expected["version"] or manifest.get("serial") != expected["serial"]:
        raise ValueError("manifest version does not match RELEASE.json")
    if set(manifest.get("files", {})) != set(PLATFORMS):
        raise ValueError("release must contain exactly five platforms")
    for platform, entry in manifest["files"].items():
        name = f"tether-{platform}" + (".exe" if platform.startswith("windows-") else "")
        binary = directory / name
        if entry["name"] != name or binary.is_symlink() or not binary.is_file():
            raise ValueError("invalid release binary")
        if binary.stat().st_size != entry["size"] or digest(binary) != entry["sha256"]:
            raise ValueError(f"binary does not match signed manifest: {name}")
    metadata = json.loads((directory / "build-info.json").read_text())
    for field in ("version", "serial"):
        if metadata[field] != expected[field]:
            raise ValueError("build metadata version mismatch")
    if metadata["source_commit"] != commit or metadata["publisher_keys"] != public_key or metadata["update_url"] != expected["channel"]:
        raise ValueError("build metadata source, publisher or channel mismatch")


def verify_packages(directory: Path) -> None:
    common = {"install.sh", "install.command", "install.ps1", "README.md", "THIRD_PARTY_LICENSES.txt", "releases/manifest.json", "releases/manifest.json.sig"}
    for system, archive_name in (("darwin", "tether-macos.zip"), ("linux", "tether-linux.tar.gz"), ("windows", "tether-windows.zip")):
        prefix = f"tether-{system}/"
        directories = {prefix.rstrip("/"), prefix + "releases"}
        files = dict()
        archive_path = directory / archive_name
        if system == "linux":
            with tarfile.open(archive_path) as archive:
                for member in archive:
                    if member.isdir():
                        if member.name.rstrip("/") not in directories:
                            raise ValueError("unexpected package directory")
                        continue
                    if not member.isfile() or not member.name.startswith(prefix) or member.name in files:
                        raise ValueError("invalid package entry")
                    files[member.name] = archive.extractfile(member).read()
        else:
            with zipfile.ZipFile(archive_path) as archive:
                for member in archive.infolist():
                    if member.is_dir():
                        if member.filename.rstrip("/") not in directories:
                            raise ValueError("unexpected package directory")
                        continue
                    if (member.external_attr >> 16) & 0o170000 == 0o120000 or not member.filename.startswith(prefix) or member.filename in files:
                        raise ValueError("invalid package entry")
                    files[member.filename] = archive.read(member)
        allowed = {prefix + path for path in common}
        allowed.update(prefix + "releases/tether-" + platform + (".exe" if system == "windows" else "") for platform in PLATFORMS if platform.startswith(system + "-"))
        if set(files) != allowed:
            raise ValueError(f"unexpected package contents: {archive_name}")
        for name, data in files.items():
            original = directory / name.removeprefix(prefix).removeprefix("releases/")
            if data != original.read_bytes():
                raise ValueError(f"package differs from release file: {archive_name}")


def verify_binaries(directory: Path, expected: dict, public_key: str) -> None:
    module = "github.com/" + expected["repository"]
    required = {
        "main.version": expected["version"],
        module + "/internal/update.Serial": str(expected["serial"]),
        module + "/internal/update.publisherKeys": public_key,
        module + "/internal/update.defaultURL": expected["channel"],
    }
    system = {"Darwin": "darwin", "Linux": "linux", "Windows": "windows"}.get(platform.system())
    architecture = {"arm64": "arm64", "aarch64": "arm64", "x86_64": "amd64", "AMD64": "amd64"}.get(platform.machine())
    for target in PLATFORMS:
        name = "tether-" + target + (".exe" if target.startswith("windows-") else "")
        info = subprocess.check_output(["go", "version", "-m", str(directory / name)], text=True)
        build = {}
        flags = []
        for line in info.splitlines():
            fields = line.strip().split("\t")
            if len(fields) == 2 and fields[0] == "build" and "=" in fields[1]:
                setting, value = fields[1].split("=", 1)
                build[setting] = value
            if "-ldflags=" in line:
                encoded = line.split("-ldflags=", 1)[1]
                flags = shlex.split(shlex.split(encoded)[0])
        expected_system, expected_architecture = target.split("-")
        if build.get("GOOS") != expected_system or build.get("GOARCH") != expected_architecture or build.get("-trimpath") != "true" or build.get("CGO_ENABLED") != "0" or f"\tpath\t{module}/cmd/tether\n" not in info:
            raise ValueError(f"binary platform or source module mismatch: {name}")
        values = dict(flags[index + 1].split("=", 1) for index, flag in enumerate(flags[:-1]) if flag == "-X")
        if flags and any(values.get(key) != value for key, value in required.items()):
            raise ValueError(f"binary build flags mismatch: {name}")
        if not flags:
            content = (directory / name).read_bytes()
            if any(value.encode() + b"\x00" not in content for value in required.values()):
                raise ValueError(f"binary release configuration marker missing: {name}")
        if target == f"{system}-{architecture}":
            reported = json.loads(subprocess.check_output([str(directory / name), "version", "--json"], text=True))
            if reported != {"version": expected["version"], "serial": expected["serial"]}:
                raise ValueError("native binary version mismatch")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("directory", type=Path)
    parser.add_argument("--public-key", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--packages", action="store_true")
    arguments = parser.parse_args()
    expected = json.loads((Path(__file__).resolve().parents[1] / "RELEASE.json").read_text())
    verify(arguments.directory, arguments.public_key, expected, arguments.commit)
    verify_binaries(arguments.directory, expected, arguments.public_key)
    if arguments.packages:
        verify_packages(arguments.directory)
    print("Release signature, platform hashes, metadata and requested packages verified")


if __name__ == "__main__":
    main()
