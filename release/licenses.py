import os
import subprocess
import sys
from pathlib import Path


def collect(root: Path) -> str:
    modules = set()
    for platform in ("darwin/arm64", "darwin/amd64", "linux/arm64", "linux/amd64", "windows/amd64"):
        system, architecture = platform.split("/")
        environment = dict(os.environ, GOOS=system, GOARCH=architecture, CGO_ENABLED="0")
        raw = subprocess.check_output(["go", "list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{end}}{{end}}", "./cmd/tether"], cwd=root, env=environment, text=True)
        modules.update(tuple(line.split("\t")) for line in raw.splitlines() if line)
    notices = []
    for module, version, directory_name in sorted(modules):
        directory = Path(directory_name)
        files = sorted(path for path in directory.iterdir() if path.is_file() and path.name.upper().startswith(("LICENSE", "COPYING", "NOTICE")))
        if not files:
            raise ValueError(f"dependency license needs review: {module}")
        for path in files:
            notices.append(f"## {module} {version} / {path.name}\n\n{path.read_text()}\n")
    for path in sorted((root / "web/app/vendor").rglob("*")):
        if path.is_file() and path.name.upper().startswith(("LICENSE", "COPYING", "NOTICE")):
            notices.append(f"## {path.relative_to(root)}\n\n{path.read_text()}\n")
    return "# Third-party licenses distributed with Tether\n\n" + "\n".join(notices)


if __name__ == "__main__":
    Path(sys.argv[1]).write_text(collect(Path(__file__).resolve().parents[1]))
