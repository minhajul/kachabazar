#!/usr/bin/env python3
"""Compare a Helm render against the Kustomize golden baseline (migration aid).

Usage: hack/compare-render.py hack/baseline/logging.yaml <(helm template ... )

Objects are matched by kind/namespace/name. Differences that the migration
introduces on purpose are normalised away before comparing:
  - Namespace objects (Helm uses --create-namespace instead)
  - Kustomize's ConfigMap/Secret hash suffixes (e.g. kachabazar-config-9h89m7m482)
  - Helm bookkeeping labels/annotations (helm.sh/chart, managed-by, instance,
    version, meta.helm.sh/*) and checksum/* pod annotations
  - Job name suffixes added per release revision (rustfs-create-bucket-3)
Everything else must match exactly. Exit status 0 = equivalent, 1 = differences.
Requires PyYAML.
"""
import difflib
import re
import sys

import yaml

HASHED = re.compile(r"^(?P<base>.+)-[a-z0-9]{10}$")
DROP_LABELS = {"helm.sh/chart", "app.kubernetes.io/managed-by",
               "app.kubernetes.io/instance", "app.kubernetes.io/version"}


def load(path):
    with open(path) as f:
        return [d for d in yaml.safe_load_all(f) if d and d.get("kind") != "Namespace"]


def unhash_names(docs):
    """Map hashed ConfigMap/Secret names to their base names, everywhere."""
    renames = {}
    for d in docs:
        if d["kind"] in ("ConfigMap", "Secret"):
            m = HASHED.match(d["metadata"]["name"])
            if m:
                renames[d["metadata"]["name"]] = m.group("base")
    if not renames:
        return docs
    text = yaml.safe_dump_all(docs, sort_keys=True)
    for old, new in renames.items():
        text = re.sub(rf"\b{re.escape(old)}\b", new, text)
    return list(yaml.safe_load_all(text))


def strip_meta(meta):
    for key in ("labels", "annotations"):
        m = meta.get(key) or {}
        for k in list(m):
            if k in DROP_LABELS or k.startswith("meta.helm.sh/") or k.startswith("checksum/"):
                del m[k]
        if key in meta and not m:
            del meta[key]


def normalise(doc):
    strip_meta(doc["metadata"])
    tmpl = (doc.get("spec") or {}).get("template")
    if isinstance(tmpl, dict) and "metadata" in tmpl:
        strip_meta(tmpl["metadata"])
        if not tmpl["metadata"]:
            del tmpl["metadata"]
    if doc["kind"] == "Job":
        doc["metadata"]["name"] = re.sub(r"-\d+$", "", doc["metadata"]["name"])
    return doc


def index(docs):
    out = {}
    for d in docs:
        d = normalise(d)
        key = f'{d["kind"]}/{d["metadata"].get("namespace", "")}/{d["metadata"]["name"]}'
        out[key] = yaml.safe_dump(d, sort_keys=True)
    return out


def main(base_path, new_path):
    base, new = index(unhash_names(load(base_path))), index(unhash_names(load(new_path)))
    status = 0
    for key in sorted(base.keys() | new.keys()):
        if key not in new:
            print(f"MISSING in render: {key}")
            status = 1
        elif key not in base:
            print(f"EXTRA in render:   {key}")
            status = 1
        elif base[key] != new[key]:
            status = 1
            print(f"DIFF {key}")
            sys.stdout.writelines(difflib.unified_diff(
                base[key].splitlines(True), new[key].splitlines(True), "baseline", "render", n=2))
    print("equivalent" if status == 0 else "\ndifferences found")
    return status


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    sys.exit(main(sys.argv[1], sys.argv[2]))
