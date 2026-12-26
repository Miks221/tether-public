import argparse
import json
import os
import shutil
import subprocess
from pathlib import Path

from verify import digest, verify, verify_binaries, verify_packages


def run(*arguments: str) -> str:
    return subprocess.check_output(list(arguments), text=True).strip()


def load_release(repository: str, tag: str) -> dict:
    endpoint = run("gh", "release", "view", tag, "--repo", repository, "--json", "apiUrl", "--jq", ".apiUrl")
    prefix = f"https://api.github.com/repos/{repository}/releases/"
    if not endpoint.startswith(prefix) or not endpoint.removeprefix(prefix).isdigit():
        raise ValueError("unexpected release API endpoint")
    return json.loads(run("gh", "api", endpoint))


def main() -> None:
    parser = argparse.ArgumentParser(description="Verify assets and publish one signed snapshot release")
    parser.add_argument("directory", type=Path)
    parser.add_argument("--public-key", required=True)
    parser.add_argument("--notes", type=Path, required=True)
    parser.add_argument("--verify-only", action="store_true")
    parser.add_argument("--draft-only", action="store_true")
    arguments = parser.parse_args()
    root = Path(__file__).resolve().parents[1]
    os.chdir(root)
    if run("git", "status", "--porcelain"):
        raise SystemExit("public source tree must be clean")
    commit = run("git", "rev-parse", "HEAD")
    expected = json.loads((root / "RELEASE.json").read_text())
    directory = arguments.directory.resolve()
    verify(directory, arguments.public_key, expected, commit)
    verify_binaries(directory, expected, arguments.public_key)
    for name in ("install.sh", "install.command", "install.ps1", "README.md"):
        shutil.copyfile(root / "install" / name, directory / name)
    if not (directory / "tether-macos.zip").exists():
        subprocess.run(["sh", "install/bundle.sh", str(directory), str(directory)], check=True)
    verify_packages(directory)
    names = {"manifest.json", "manifest.json.sig", "build-info.json", "THIRD_PARTY_LICENSES.txt", "install.sh", "install.command", "install.ps1", "README.md", "tether-macos.zip", "tether-linux.tar.gz", "tether-windows.zip"}
    names.update(entry["name"] for entry in json.loads((directory / "manifest.json").read_text())["files"].values())
    if {path.name for path in directory.iterdir()} - names - {"SHA256SUMS"}:
        raise SystemExit("unexpected file in publication directory")
    sums = "".join(f"{digest(directory / name)}  {name}\n" for name in sorted(names))
    (directory / "SHA256SUMS").write_text(sums)
    names.add("SHA256SUMS")
    if arguments.verify_only:
        print("Verified; no remote changes")
        return
    repository = expected["repository"]
    repo = json.loads(run("gh", "repo", "view", repository, "--json", "visibility,nameWithOwner"))
    if repo["visibility"] != "PUBLIC" or repo["nameWithOwner"] != repository:
        raise SystemExit("unexpected public repository")
    remote_commit = run("gh", "api", f"repos/{repository}/commits/main", "--jq", ".sha")
    if remote_commit != commit:
        raise SystemExit("public main does not match local source")
    tag = "v" + expected["version"]
    tag_commit = run("git", "rev-list", "-n", "1", tag)
    remote_tag = run("gh", "api", f"repos/{repository}/commits/{tag}", "--jq", ".sha")
    if tag_commit != commit or remote_tag != commit:
        raise SystemExit("release tag does not match source")
    previous = subprocess.run(["gh", "release", "view", tag, "--repo", repository, "--json", "isDraft"], capture_output=True, text=True)
    if previous.returncode == 0:
        if not json.loads(previous.stdout)["isDraft"]:
            raise SystemExit("release is already public; refusing to replace assets")
        subprocess.run(["gh", "release", "upload", tag, "--repo", repository, "--clobber", *[str(directory / name) for name in sorted(names)]], check=True)
    else:
        subprocess.run(["gh", "release", "create", tag, "--repo", repository, "--verify-tag", "--draft", "--title", f"Tether {expected['version']}", "--notes-file", str(arguments.notes.resolve()), *[str(directory / name) for name in sorted(names)]], check=True)
    release = load_release(repository, tag)
    assets = {asset["name"]: asset for asset in release["assets"]}
    if set(assets) != names:
        raise SystemExit("draft assets differ from local publication set")
    for name, asset in assets.items():
        if asset["size"] != (directory / name).stat().st_size or asset.get("digest") != "sha256:" + digest(directory / name):
            raise SystemExit("uploaded asset verification failed; release remains a draft")
    if arguments.draft_only:
        print("Assets verified; release remains a draft")
        return
    checks = json.loads(run("gh", "run", "list", "--repo", repository, "--workflow", "check.yml", "--branch", "main", "--commit", commit, "--json", "status,conclusion"))
    if not any(check["status"] == "completed" and check["conclusion"] == "success" for check in checks):
        raise SystemExit("snapshot checks have not passed; release remains a draft")
    subprocess.run(["gh", "release", "edit", tag, "--repo", repository, "--draft=false", "--latest"], check=True)
    print(run("gh", "release", "view", tag, "--repo", repository, "--json", "url", "--jq", ".url"))


if __name__ == "__main__":
    main()
