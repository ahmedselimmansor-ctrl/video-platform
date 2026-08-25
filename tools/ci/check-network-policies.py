#!/usr/bin/env python3
"""Fail when a NetworkPolicy allows a call in one direction only.

NetworkPolicy is evaluated at both ends: traffic flows only if the source's
egress permits the destination *and* the destination's ingress permits the
source. Allowing one and not the other looks correct in review — the manifest
that names the caller is right there — and drops every packet at runtime.

That is exactly how engagement-service ended up unreachable: its ingress named
api-gateway explicitly, while the gateway's egress selected `tier: backend`, a
label engagement-service did not carry. Every view beacon, reaction, comment
and progress write would have been dropped in production.
"""

from __future__ import annotations

import subprocess
import sys

OVERLAY = "infra/k8s/base"


def render():
    import yaml

    out = subprocess.run(
        ["kubectl", "kustomize", OVERLAY], capture_output=True, text=True, check=True
    ).stdout
    return [doc for doc in yaml.safe_load_all(out) if doc]


def pod_labels(docs) -> dict[str, dict[str, str]]:
    """Workload name to the labels its pods actually carry."""
    labels = {}
    for doc in docs:
        if doc.get("kind") in ("Deployment", "StatefulSet"):
            labels[doc["metadata"]["name"]] = (
                doc["spec"]["template"]["metadata"].get("labels") or {}
            )
    return labels


def selects(selector: dict, labels: dict[str, str]) -> bool:
    """Whether a podSelector matches a set of pod labels."""
    match = (selector or {}).get("matchLabels") or {}
    # An empty selector matches every pod in the namespace.
    if not match:
        return True
    return all(labels.get(k) == v for k, v in match.items())


def container_ports(docs) -> dict[str, set[int]]:
    """Workload name to the ports its containers listen on."""
    ports: dict[str, set[int]] = {}
    for doc in docs:
        if doc.get("kind") not in ("Deployment", "StatefulSet"):
            continue
        found = set()
        for container in doc["spec"]["template"]["spec"].get("containers") or []:
            for port in container.get("ports") or []:
                if isinstance(port.get("containerPort"), int):
                    found.add(port["containerPort"])
        ports[doc["metadata"]["name"]] = found
    return ports


def rule_reaches_port(rule: dict, dest_ports: set[int]) -> bool:
    """Whether a rule's port restriction permits any of the destination's ports.

    A rule with no `ports` allows every port. This check is the difference
    between catching the engagement-service bug and missing it: the gateway's
    remaining egress rules are ipBlocks restricted to 6379 and 443, which look
    permissive if you only ask whether an ipBlock is present.
    """
    allowed = rule.get("ports")
    if not allowed:
        return True
    if not dest_ports:
        # Nothing to compare against; do not invent a failure.
        return True
    return any(p.get("port") in dest_ports for p in allowed)


def egress_allows(policy: dict, dest_labels: dict[str, str], dest_ports: set[int]) -> bool:
    """Whether this policy's egress permits reaching a pod with these labels."""
    spec = policy["spec"]
    if "Egress" not in (spec.get("policyTypes") or []):
        # No egress policy type means egress is unrestricted.
        return True

    for rule in spec.get("egress") or []:
        if not rule_reaches_port(rule, dest_ports):
            continue

        peers = rule.get("to")
        # A rule with no `to` allows every destination.
        if not peers:
            return True
        for peer in peers:
            if "podSelector" in peer and selects(peer["podSelector"], dest_labels):
                return True
            # An ipBlock may cover the pod CIDR, which is not resolvable from
            # the manifests. Treated as permissive only once its port
            # restriction has already been checked above.
            if "ipBlock" in peer:
                return True
    return False


def declared_upstreams(docs) -> dict[str, set[str]]:
    """Workload name to the services it says it calls.

    Read from `*_SERVICE_URL` environment variables, which is where every
    service in this repository names its upstreams. This is the direction the
    ingress-side check cannot see: a destination that simply forgot to list a
    caller has no rule to notice the absence of.
    """
    upstreams: dict[str, set[str]] = {}
    for doc in docs:
        if doc.get("kind") not in ("Deployment", "StatefulSet"):
            continue
        found = set()
        for container in doc["spec"]["template"]["spec"].get("containers") or []:
            for env in container.get("env") or []:
                name, value = env.get("name", ""), env.get("value")
                if not name.endswith("_SERVICE_URL") or not isinstance(value, str):
                    continue
                # http://video-service:8082 -> video-service
                host = value.split("//")[-1].split(":")[0].split("/")[0]
                if host and host not in ("localhost", "127.0.0.1"):
                    found.add(host)
        upstreams[doc["metadata"]["name"]] = found
    return upstreams


def ingress_allows(policy: dict, caller_labels: dict[str, str], dest_ports: set[int]) -> bool:
    """Whether this policy's ingress admits a pod with these labels."""
    spec = policy["spec"]
    if "Ingress" not in (spec.get("policyTypes") or []):
        return True

    for rule in spec.get("ingress") or []:
        if not rule_reaches_port(rule, dest_ports):
            continue
        peers = rule.get("from")
        # A rule with no `from` admits everything — that is how the probe and
        # scrape rules in these manifests are written.
        if not peers:
            return True
        for peer in peers:
            if "podSelector" in peer and selects(peer["podSelector"], caller_labels):
                return True
            if "ipBlock" in peer:
                return True
    return False


def main() -> int:
    docs = render()
    labels = pod_labels(docs)
    ports = container_ports(docs)
    policies = [d for d in docs if d.get("kind") == "NetworkPolicy"]
    by_name = {p["metadata"]["name"]: p for p in policies}

    failures = 0
    checked = 0

    for policy in policies:
        dest = policy["metadata"]["name"]
        dest_labels = labels.get(dest)
        if dest_labels is None:
            continue

        for rule in policy["spec"].get("ingress") or []:
            for peer in rule.get("from") or []:
                selector = peer.get("podSelector")
                if not selector:
                    continue

                # Which workloads does this ingress rule name as callers?
                callers = [n for n, l in labels.items() if selects(selector, l)]
                for caller in callers:
                    caller_policy = by_name.get(caller)
                    if caller_policy is None:
                        continue
                    checked += 1
                    if not egress_allows(caller_policy, dest_labels, ports.get(dest, set())):
                        print(
                            f"::error::{dest} ingress allows {caller}, but {caller}'s "
                            f"egress does not permit reaching it — the traffic is "
                            f"dropped at the source"
                        )
                        failures += 1

    # The other direction: a service that names an upstream must be permitted
    # to reach it, at both ends. This is what the ingress-side pass above
    # cannot see — a destination that never listed a caller has no rule whose
    # asymmetry could be noticed.
    for caller, upstreams in declared_upstreams(docs).items():
        caller_policy = by_name.get(caller)
        caller_labels = labels.get(caller, {})
        for dest in sorted(upstreams):
            if dest not in labels:
                print(f"::error::{caller} names upstream '{dest}', which is not a workload here")
                failures += 1
                continue

            checked += 1
            dest_ports = ports.get(dest, set())

            if caller_policy is not None and not egress_allows(
                caller_policy, labels[dest], dest_ports
            ):
                print(
                    f"::error::{caller} calls {dest}, but its own egress does not "
                    f"permit reaching it"
                )
                failures += 1

            dest_policy = by_name.get(dest)
            if dest_policy is not None and not ingress_allows(
                dest_policy, caller_labels, dest_ports
            ):
                print(
                    f"::error::{caller} calls {dest}, but {dest}'s ingress does not "
                    f"admit it — the call is dropped at the destination"
                )
                failures += 1

    # A rule with no `from` admits every pod in the cluster on that port, which
    # silently negates the caller list above it — the restriction reads as
    # enforced and is not. Eight services here were open this way.
    workloads = set(labels)
    for policy in policies:
        name = policy["metadata"]["name"]
        for rule in policy["spec"].get("ingress") or []:
            if rule.get("from"):
                continue
            shown = ",".join(str(p.get("port")) for p in rule.get("ports") or []) or "all ports"
            print(
                f"::error::{name} has an ingress rule with no `from`, admitting every "
                f"pod in the cluster on {shown}"
            )
            failures += 1

    # And the reverse: a policy so tight the metrics collector cannot reach it.
    # The HPAs scale on http_requests_per_second, so no scrape path means the
    # custom metric never arrives and the autoscaler quietly falls back to CPU.
    for policy in policies:
        name = policy["metadata"]["name"]
        if name not in workloads:
            continue
        scrapable = any(
            (peer.get("namespaceSelector") or {}).get("matchLabels", {}).get(
                "kubernetes.io/metadata.name"
            )
            == "gmp-system"
            for rule in policy["spec"].get("ingress") or []
            for peer in rule.get("from") or []
        )
        if not scrapable:
            print(
                f"::error::{name} has no ingress path for the managed-prometheus "
                f"collector, so its HPA custom metric will never arrive"
            )
            failures += 1

    if failures:
        print(f"\n{failures} NetworkPolicy problem(s).")
        return 1

    print(f"network policies: {checked} caller/destination pair(s) allowed at both ends")
    return 0


if __name__ == "__main__":
    sys.exit(main())
