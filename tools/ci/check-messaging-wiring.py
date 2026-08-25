#!/usr/bin/env python3
"""Fail when a topic or subscription is declared but not wired, or wired but not declared.

Both directions are silent failures in production, which is why this exists:

  A manifest naming a subscription Terraform does not create gives a service
  that starts, passes its probes, and consumes nothing. There is no error —
  the subscription simply is not there.

  A subscription Terraform creates that nothing consumes accumulates an
  unacked backlog until its retention expires, and the feature it was meant
  to drive silently never happens.

Every gap this checks for was a real one in this repository.
"""

from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

PUBSUB_TF = Path("infra/terraform/modules/pubsub/main.tf")
MANIFESTS = Path("infra/k8s/base")

# DLQs are drained by operator tooling during an incident, not by a service.
EXEMPT_SUBSCRIPTIONS = {"dead-letter"}


def declared() -> tuple[set[str], set[str]]:
    text = PUBSUB_TF.read_text()
    topics = set(re.findall(r'^\s{4}"([a-z]+\.[a-z]+)" = \{', text, re.MULTILINE))
    subs = set(re.findall(r'^\s{4}"([a-z-]+-sub)" = \{', text, re.MULTILINE))
    return topics, subs


def referenced_in_manifests() -> tuple[set[str], set[str]]:
    topics: set[str] = set()
    subs: set[str] = set()
    for manifest in MANIFESTS.glob("*.yaml"):
        text = manifest.read_text()
        topics |= set(re.findall(r"name: TOPIC_[A-Z_]+,?\s*(?:value: )?([a-z]+\.[a-z]+)", text))
        subs |= set(re.findall(r"name: SUB_[A-Z_]+,?\s*(?:value: )?([a-z-]+-sub)", text))
    return topics, subs


def referenced_in_code(name: str) -> bool:
    """Whether anything names this topic or subscription.

    Both service sources and the deployment manifests count. A manifest env var
    naming a subscription *is* the wiring — the service reads the name from the
    environment rather than hard-coding it, so requiring the literal in source
    would report every correctly-configured consumer as missing.

    Note the .yml as well as .yaml: Spring's application.yml carries the
    defaults, and leaving that extension out reported two live consumers as
    absent the first time this ran.
    """
    result = subprocess.run(
        ["grep", "-rl", "--include=*.go", "--include=*.ts", "--include=*.java",
         "--include=*.py", "--include=*.yaml", "--include=*.yml",
         name, "services/", "pipelines/", "infra/k8s/"],
        capture_output=True, text=True, check=False,
    )
    return any(line and "/gen/" not in line and "node_modules" not in line
               for line in result.stdout.splitlines())


def main() -> int:
    topics, subs = declared()
    manifest_topics, manifest_subs = referenced_in_manifests()
    failures = 0

    for name in sorted(manifest_topics - topics):
        print(f"::error::manifests name topic '{name}', which Terraform does not declare")
        failures += 1
    for name in sorted(manifest_subs - subs):
        print(f"::error::manifests name subscription '{name}', which Terraform does not create")
        failures += 1

    # A subscription nothing reads is a backlog that grows until retention
    # expires, and a feature that silently never happens.
    for name in sorted(subs):
        if any(name.startswith(prefix) for prefix in EXEMPT_SUBSCRIPTIONS):
            continue
        if not referenced_in_code(name):
            print(f"::error::subscription '{name}' is created but nothing consumes it")
            failures += 1

    # A topic nothing writes is dead infrastructure that reads as a working
    # feature to anyone looking at the configuration.
    for name in sorted(topics):
        if not referenced_in_code(name):
            print(f"::error::topic '{name}' is created but nothing references it")
            failures += 1

    if failures:
        print(f"\n{failures} messaging wiring problem(s).")
        return 1

    print(f"messaging wiring: {len(topics)} topic(s) and {len(subs)} subscription(s), all wired")
    return 0


if __name__ == "__main__":
    sys.exit(main())
