#!/usr/bin/env python3
"""Fetch the pinned public Harness checkout the repository-routing tests import.

Usage: python3 scripts/fetch-routing-harness.py <empty-directory>

The revision is cmd/divybot/testdata/routing/harness-revision. The checkout path
is printed for ROUTING_HARNESS_SOURCE. Every git step is bounded. Only tests and
CI use this; divybot's launch path reads its configured local checkout and
never fetches Harness (orchid#149).
"""
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parents[1]
REPOSITORY = "https://github.com/rickylabs/harness"
STEP_TIMEOUT = 300


def git(step: str, dest: pathlib.Path, *args: str, capture: bool = False) -> str:
    try:
        done = subprocess.run(["git", "-C", str(dest), *args], check=True, timeout=STEP_TIMEOUT,
                              stdout=subprocess.PIPE if capture else sys.stderr, text=True)
    except subprocess.TimeoutExpired:
        sys.exit(f"git {step} exceeded {STEP_TIMEOUT}s")
    except subprocess.CalledProcessError as failure:
        sys.exit(f"git {step} failed with exit {failure.returncode}")
    return done.stdout.strip() if capture else ""


def main() -> int:
    if len(sys.argv) != 2:
        sys.exit("usage: python3 scripts/fetch-routing-harness.py <empty-directory>")
    revision = (ROOT / "cmd/divybot/testdata/routing/harness-revision").read_text().strip()
    if not re.fullmatch(r"[0-9a-f]{40}", revision):
        sys.exit("pinned Harness revision is malformed")
    dest = pathlib.Path(sys.argv[1]).resolve()
    dest.mkdir(parents=True, exist_ok=True)
    if any(dest.iterdir()):
        sys.exit(f"{dest} is not empty")
    git("init", dest, "init", "-q")
    git("fetch", dest, "fetch", "-q", "--depth", "1", "--no-tags", REPOSITORY, revision)
    git("checkout", dest, "-c", "advice.detachedHead=false", "checkout", "-q", "FETCH_HEAD")
    if git("rev-parse", dest, "rev-parse", "HEAD", capture=True) != revision:
        sys.exit("fetched Harness revision differs from the pin")
    print(dest)
    return 0


if __name__ == "__main__":
    sys.exit(main())
