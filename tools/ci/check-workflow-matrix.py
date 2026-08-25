#!/usr/bin/env python3
"""Fail if a workflow references a matrix key its own job does not define.

GitHub expands an undefined expression to the empty string rather than erroring,
so `working-directory: ${{ matrix.path }}` in a job whose matrix only defines
`service` does not fail — it silently runs the step at the repository root. The
symptom surfaces far from the cause: here it was `npm ci` reporting a missing
package-lock.json, in a job whose files had not been touched.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

import yaml

# Only inside a ${{ }} expression. Matching `matrix.` anywhere in the file
# would flag ordinary text — this script's own filename contains
# "matrix.py", which is exactly how the first version reported itself.
EXPRESSION = re.compile(r"\$\{\{(.*?)\}\}", re.DOTALL)
MATRIX_REF = re.compile(r"\bmatrix\.([A-Za-z_][A-Za-z0-9_-]*)")

# Provided by GitHub on every matrix job, whether or not the matrix names them.
BUILTIN_KEYS = {"include", "exclude"}


def defined_keys(job: dict) -> set[str]:
    matrix = (job.get("strategy") or {}).get("matrix") or {}
    if not isinstance(matrix, dict):
        return set()
    keys = set(matrix.keys()) - BUILTIN_KEYS
    for entry in matrix.get("include") or []:
        if isinstance(entry, dict):
            keys |= set(entry.keys())
    return keys


def referenced_keys(job: dict) -> set[str]:
    # str() rather than a recursive walk: every value that can carry an
    # expression stringifies to something containing it, and missing a nested
    # one would defeat the point of the check.
    keys: set[str] = set()
    for expression in EXPRESSION.findall(str(job)):
        keys |= set(MATRIX_REF.findall(expression))
    return keys


def main(paths: list[str]) -> int:
    failures = 0

    for path in paths:
        workflow = yaml.safe_load(Path(path).read_text())
        for job_id, job in (workflow.get("jobs") or {}).items():
            if not isinstance(job, dict):
                continue

            undefined = referenced_keys(job) - defined_keys(job)
            if not undefined:
                continue

            failures += 1
            for key in sorted(undefined):
                print(
                    f"::error file={path}::job '{job_id}' references "
                    f"matrix.{key}, which its matrix does not define"
                )

    if failures:
        print(f"\n{failures} job(s) reference an undefined matrix key.")
        return 1

    print(f"checked {len(paths)} workflow file(s): every matrix reference resolves")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:] or [str(p) for p in Path(".github/workflows").glob("*.yml")]))
