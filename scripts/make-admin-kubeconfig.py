#!/usr/bin/env python3
"""Build a cluster-admin kubeconfig for sagax-agent from an existing kubeconfig.

The source file is only read. All kubectl calls use --kubeconfig, so the global
kubeconfig is never modified.
"""
import argparse
import json
import os
import subprocess
import sys


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--source", default=os.path.expanduser("~/.kube/config"))
    parser.add_argument("--out", required=True)
    parser.add_argument("--cluster-name", default="a")
    parser.add_argument("--server", default="")
    parser.add_argument("--context-name", default="sagax-admin")
    parser.add_argument("--user-name", default="cluster-admin")
    parser.add_argument("--marker", default="")
    args = parser.parse_args()

    raw = subprocess.check_output(
        ["kubectl", "--kubeconfig", args.source, "config", "view", "--raw", "-o", "json"],
        text=True,
    )
    doc = json.loads(raw)
    if not doc.get("clusters"):
        print("source kubeconfig has no clusters", file=sys.stderr)
        return 1
    cluster = dict(doc["clusters"][0]["cluster"])
    if args.server:
        cluster["server"] = args.server
    if "kubernetes.default.svc" in cluster.get("server", ""):
        print("refusing to emit kubeconfig with kubernetes.default.svc", file=sys.stderr)
        return 1
    user = {}
    for candidate in doc.get("users", []):
        if candidate.get("name", "").endswith("admin") or "client-certificate-data" in candidate.get("user", {}):
            user = dict(candidate["user"])
            break
    if not user:
        print("source kubeconfig has no client certificate user", file=sys.stderr)
        return 1
    out = {
        "apiVersion": "v1",
        "kind": "Config",
        "preferences": {},
        "clusters": [
            {
                "name": args.cluster_name,
                "cluster": cluster,
            }
        ],
        "users": [
            {
                "name": args.user_name,
                "user": user,
            }
        ],
        "contexts": [
            {
                "name": args.context_name,
                "context": {"cluster": args.cluster_name, "user": args.user_name},
            }
        ],
        "current-context": args.context_name,
    }
    if args.marker:
        out["extensions"] = [
            {"name": "sagax.test/marker", "extension": {"value": args.marker}}
        ]
    parent = os.path.dirname(os.path.abspath(args.out))
    os.makedirs(parent, exist_ok=True)
    with open(args.out, "w", encoding="utf-8") as f:
        json.dump(out, f, indent=2)
        f.write("\n")
    os.chmod(args.out, 0o600)
    print(args.out)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
