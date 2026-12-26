import hashlib
import json
import subprocess
import tempfile
from pathlib import Path


def reviewed(finding: dict, root: Path, fixtures: dict) -> bool:
    path = Path(finding["File"])
    if path.is_absolute():
        path = path.relative_to(root)
    if ".." in path.parts:
        return False
    key = f"{path.as_posix()}:{finding['RuleID']}:{finding['StartLine']}"
    expected = fixtures.get(key)
    if expected is None:
        return False
    lines = (root / path).read_bytes().splitlines()
    start = finding["StartLine"] - 1
    end = finding["EndLine"]
    return hashlib.sha256(b"\n".join(lines[start:end])).hexdigest() == expected["sha256"]


def main() -> None:
    root = Path(__file__).resolve().parents[1]
    fixtures = json.loads((root / "release/synthetic-fixtures.json").read_text())
    with tempfile.TemporaryDirectory(prefix="tether-scan-") as temporary:
        report = Path(temporary) / "findings.json"
        result = subprocess.run(["gitleaks", "dir", ".", "--redact=100", "--no-banner", "--log-level", "error", "--report-format", "json", "--report-path", str(report)], cwd=root, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if result.returncode not in (0, 1) or not report.is_file():
            raise SystemExit("Gitleaks failed; publication blocked")
        findings = json.loads(report.read_text())
        failures = [finding for finding in findings if not reviewed(finding, root, fixtures)]
        for finding in failures:
            print(f"Unreviewed finding: {finding['File']}:{finding['StartLine']} ({finding['RuleID']})")
        if failures:
            raise SystemExit(1)
        print(f"Gitleaks passed with {len(findings)} content-pinned synthetic fixture matches")


if __name__ == "__main__":
    main()
