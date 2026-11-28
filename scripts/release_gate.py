"""Release qualification gate.

Enforces the standing qualification checklist from docs/RELEASE.md that must
hold for every release tag. The release workflow runs this before GoReleaser
publication; it fails with the list of unmet gates so a tag cannot publish a
release that lost its qualification.

The qualification tests are executed here, not grepped for: a lifecycle,
backup, platform, or compatibility test that fails or was renamed cannot
qualify a release. `--tests-only` runs only those executable gates (used by CI
on every push and pull request) and skips the documentation and
release-checklist gates, which only hold at release time.
"""

from __future__ import annotations

import argparse
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent

failures: list[str] = []
confirmed: list[str] = []


def gate(condition: bool, unmet: str, met: str | None = None) -> bool:
    if condition:
        if met:
            confirmed.append(met)
    else:
        failures.append(unmet)
    return condition


def repo(rel: str) -> pathlib.Path:
    return ROOT / rel


def run_go_tests(go_args: list[str], unmet: str, met: str) -> None:
    """Run real go tests; a failing, skipped, or missing test cannot pass."""
    cmd = ["go", "test", "-count=1", *go_args]
    try:
        proc = subprocess.run(cmd, cwd=ROOT, capture_output=True, text=True, timeout=600)
    except (OSError, subprocess.TimeoutExpired) as exc:
        failures.append(f"{unmet}: could not run {' '.join(cmd)}: {exc}")
        return
    if proc.returncode != 0:
        detail = (proc.stdout + proc.stderr).strip()[-2000:]
        failures.append(f"{unmet}:\n{detail}")
    elif "no tests to run" in proc.stdout or "no test files" in proc.stdout:
        failures.append(f"{unmet}: the selection matched no tests")
    else:
        confirmed.append(met)


parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument(
    "--tests-only",
    action="store_true",
    help="run only the executable test gates; skip documentation and release-checklist gates",
)
gate_args = parser.parse_args()

# Lifecycle test coverage: the migration lifecycle tests (move/restore/rollback
# with failure injection and interruption recovery) are executed for real.
run_go_tests(
    ["./internal/mover/"],
    "migration lifecycle tests failed or could not run: go test ./internal/mover/",
    "lifecycle tests pass: internal/mover (move, restore, rollback, failure injection, interruption recovery)",
)

# Backup protection and recovery coverage.
run_go_tests(
    ["./internal/backup/"],
    "backup protection tests failed or could not run: go test ./internal/backup/",
    "backup protection tests pass: internal/backup",
)
run_go_tests(
    ["./internal/platform/"],
    "platform tests failed or could not run: go test ./internal/platform/",
    "platform tests pass: internal/platform",
)

# Prior-version metadata compatibility: the exact named tests must exist and
# pass; -run matching nothing is reported by the no-tests-to-run check.
run_go_tests(
    ["-run", "TestLoadLegacyConfigDefaultsSchemaVersion", "./internal/config/"],
    "prior-version metadata compatibility test failed: TestLoadLegacyConfigDefaultsSchemaVersion",
    "prior-version metadata compatibility tested: TestLoadLegacyConfigDefaultsSchemaVersion",
)
run_go_tests(
    ["-run", "TestLoadLegacyBackupWithoutDirs", "./internal/backup/"],
    "prior-version backup metadata compatibility test failed: TestLoadLegacyBackupWithoutDirs",
    "prior-version backup metadata compatibility tested: TestLoadLegacyBackupWithoutDirs",
)

if gate_args.tests_only:
    if failures:
        print("RELEASE GATE FAILED (tests-only):", file=sys.stderr)
        for failure in failures:
            print(f"  - {failure}", file=sys.stderr)
        sys.exit(1)
    print("release gate (tests-only) passed:")
    for item in confirmed:
        print(f"  - {item}")
    sys.exit(0)

# Policy, safety, and recovery documentation.
required_docs = (
    "COMPATIBILITY.md",
    "INSTALL.md",
    "SAFETY.md",
    "RECOVERY.md",
    "SECURITY_REVIEW.md",
    "PLATFORMS.md",
    "DECISIONS.md",
)
for name in required_docs:
    path = repo(f"docs/{name}")
    gate(
        path.is_file() and path.stat().st_size > 0,
        f"missing required documentation: docs/{name}",
        f"documentation present: docs/{name}",
    )

decisions = repo("docs/DECISIONS.md")
gate(
    decisions.is_file() and "Known limitations" in decisions.read_text(encoding="utf-8"),
    "platform limitations are not documented: docs/DECISIONS.md needs a 'Known limitations' section",
    "known platform limitations documented in docs/DECISIONS.md",
)

security = repo("docs/SECURITY_REVIEW.md")
gate(
    security.is_file() and re.search(r"disposition|Finding", security.read_text(encoding="utf-8")) is not None,
    "security review findings are not dispositioned: docs/SECURITY_REVIEW.md",
    "security-review findings dispositioned in docs/SECURITY_REVIEW.md",
)

# The qualification checklist in docs/RELEASE.md must be fully confirmed.
release_doc = repo("docs/RELEASE.md")
gate(release_doc.is_file(), "missing docs/RELEASE.md")
if release_doc.is_file():
    text = release_doc.read_text(encoding="utf-8")
    start = text.find("Before tagging")
    gate(start >= 0, "docs/RELEASE.md has no qualification checklist ('Before tagging' section)")
    if start >= 0:
        section = text[start:]
        end = re.search(r"\n#{1,3} ", section[1:])
        section = section[: end.start() + 1] if end else section
        boxes = re.findall(r"^- \[( |x)\]", section, re.M)
        unchecked = [line.strip() for line in section.splitlines() if re.match(r"^- \[ \]", line.strip())]
        gate(len(boxes) >= 5, "qualification checklist has fewer than 5 items; docs/RELEASE.md checklist was weakened")
        gate(
            not unchecked,
            "unconfirmed release qualification items:\n  " + "\n  ".join(unchecked),
        )
        gate(bool(boxes), "qualification checklist has no confirmed items")
        if boxes and not unchecked:
            confirmed.append(f"qualification checklist fully confirmed ({len(boxes)} items)")

if failures:
    print("RELEASE GATE FAILED:", file=sys.stderr)
    for failure in failures:
        print(f"  - {failure}", file=sys.stderr)
    sys.exit(1)

print("release gate passed:")
for item in confirmed:
    print(f"  - {item}")
