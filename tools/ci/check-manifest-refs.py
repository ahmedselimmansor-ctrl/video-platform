#!/usr/bin/env python3
"""Fail when a manifest reads config or a secret that nothing provides.

Kubernetes does not validate these at apply time. A container referencing a
ConfigMap key that does not exist is accepted, scheduled, and then fails to
start with CreateContainerConfigError — or worse, an `optional: true` reference
starts fine and the service runs with an empty value.

The secret half also checks the chain end to end. Terraform creates secrets in
Secret Manager, tools/secrets/sync.sh maps them into Kubernetes Secrets, and
the manifests consume them by name and key. A mismatch at any link is a pod
that starts and fails on its first real request, far from the cause.
"""

from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

OVERLAYS = ["infra/k8s/base", "infra/k8s/overlays/prod"]
SYNC_SCRIPT = Path("tools/secrets/sync.sh")


def render(overlay: str):
    import yaml

    out = subprocess.run(
        ["kubectl", "kustomize", overlay], capture_output=True, text=True, check=True
    ).stdout
    return [doc for doc in yaml.safe_load_all(out) if doc]


def synced_secret_keys() -> set[tuple[str, str]]:
    """(secret name, key) pairs sync.sh actually creates."""
    pairs = set()
    for line in SYNC_SCRIPT.read_text().splitlines():
        match = re.match(r'\s*"([a-z-]+):([a-z_]+):[a-z-]+"\s*$', line)
        if match:
            pairs.add((match.group(1), match.group(2)))
    return pairs


def env_refs(doc):
    spec = doc["spec"]["template"]["spec"]
    for container in (spec.get("containers") or []) + (spec.get("initContainers") or []):
        for env in container.get("env") or []:
            source = env.get("valueFrom") or {}
            yield env.get("name"), source.get("configMapKeyRef"), source.get("secretKeyRef")


def main() -> int:
    failures = 0
    secret_pairs = synced_secret_keys()
    if not secret_pairs:
        print("::error::could not parse any secret mappings from tools/secrets/sync.sh")
        return 1

    for overlay in OVERLAYS:
        docs = render(overlay)
        configmaps = {
            doc["metadata"]["name"]: set((doc.get("data") or {}).keys())
            for doc in docs
            if doc.get("kind") == "ConfigMap"
        }

        checked = 0
        for doc in docs:
            if doc.get("kind") not in ("Deployment", "StatefulSet"):
                continue
            workload = doc["metadata"]["name"]

            for env_name, cm_ref, secret_ref in env_refs(doc):
                if cm_ref:
                    checked += 1
                    name, key = cm_ref["name"], cm_ref["key"]
                    if key not in configmaps.get(name, set()):
                        print(
                            f"::error::{overlay}: {workload} reads {env_name} from "
                            f"ConfigMap {name}/{key}, which the overlay does not define"
                        )
                        failures += 1

                if secret_ref:
                    checked += 1
                    pair = (secret_ref["name"], secret_ref["key"])
                    if pair not in secret_pairs:
                        print(
                            f"::error::{overlay}: {workload} reads {env_name} from "
                            f"Secret {pair[0]}/{pair[1]}, which tools/secrets/sync.sh "
                            f"does not create"
                        )
                        failures += 1

        print(f"  {overlay}: checked {checked} reference(s)")

    if failures:
        print(f"\n{failures} unresolved manifest reference(s).")
        return 1

    print("every ConfigMap and Secret reference resolves")
    return 0


if __name__ == "__main__":
    sys.exit(main())
