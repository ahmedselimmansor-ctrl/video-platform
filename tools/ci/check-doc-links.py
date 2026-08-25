#!/usr/bin/env python3
"""Fail when documentation points at a file, heading, or flag that does not exist.

Docs rot silently. Nothing compiles them, so a path that was right when it was
written stays in the file long after the code moved — and the moment it costs
something is the moment someone is following it under pressure.

The runbook's DLQ replay command was the case worth writing this for: it named
`./tools/replay` (the tool is at `tools/dlq-replay`) with a `--video-id` flag
that does not exist. Two errors in a row, discovered mid-incident.
"""

from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

DOCS = sorted(Path("docs").glob("*.md")) + [Path("README.md")]

# Repo-relative paths that appear in prose and commands.
PATH_RE = re.compile(
    r"(?:\./)?((?:tools|infra|services|proto|web|mobile|deploy|pipelines)/[A-Za-z0-9._/-]+)"
)
LINK_RE = re.compile(r"\[([^\]]+)\]\(([^)]+)\)")

# `kubectl ... deploy/<name>` is a Kubernetes resource, not a path.
EXEMPT_PREFIXES = ("deploy/api-gateway",)


def is_placeholder(path: str) -> bool:
    return any(ch in path for ch in "<>$*") or "..." in path


def is_generated(path: str) -> bool:
    """Whether git ignores this path.

    Generated output — protobuf stubs, build directories — is referenced in the
    docs by design and is absent from a fresh checkout. Testing the working
    tree instead of asking git made this guard pass locally, where the stubs
    had been generated, and fail in CI, where they had not.
    """
    return (
        subprocess.run(
            ["git", "check-ignore", "-q", path], capture_output=True, check=False
        ).returncode
        == 0
    )


def anchor_of(heading: str) -> str:
    return re.sub(r"[^a-z0-9 -]", "", heading.lower()).replace(" ", "-")


def check_links(doc: Path) -> int:
    """Markdown links to files in the repository, including their anchors."""
    failures = 0
    for _text, target in LINK_RE.findall(doc.read_text()):
        if target.startswith(("http://", "https://", "#", "mailto:")):
            continue

        path_part, _, anchor = target.partition("#")
        resolved = (doc.parent / path_part).resolve()
        if not resolved.exists():
            print(f"::error file={doc}::link to '{target}' — no such file")
            failures += 1
            continue

        if anchor and resolved.suffix == ".md":
            headings = {
                anchor_of(h) for h in re.findall(r"^#+\s+(.*)$", resolved.read_text(), re.MULTILINE)
            }
            if anchor not in headings:
                print(f"::error file={doc}::link to '{target}' — no such heading")
                failures += 1
    return failures


def check_paths(doc: Path) -> int:
    """Bare repo paths mentioned in prose or shell blocks."""
    failures = 0
    for path in sorted(set(PATH_RE.findall(doc.read_text()))):
        path = path.rstrip(".,)`")
        if is_placeholder(path) or path.startswith(EXEMPT_PREFIXES):
            continue
        if is_generated(path):
            continue
        if not Path(path).exists():
            print(f"::error file={doc}::references '{path}' — no such path")
            failures += 1
    return failures


def main() -> int:
    failures = sum(check_links(doc) + check_paths(doc) for doc in DOCS)

    if failures:
        print(f"\n{failures} broken documentation reference(s).")
        return 1

    print(f"documentation: {len(DOCS)} file(s), every path and link resolves")
    return 0


if __name__ == "__main__":
    sys.exit(main())
