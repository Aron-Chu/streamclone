"""Describe one amd64 emote image and its BuildKit evidence for the release signer."""
import json
import re
import subprocess
import sys

IMAGE = "ghcr.io/aron-chu/streamclone/emote"
PREDICATES = {
    "https://spdx.dev/Document": "sbom",
    "https://slsa.dev/provenance/v1": "provenance",
    "https://slsa.dev/provenance/v0.2": "provenance",
}


def digest(value):
    if not isinstance(value, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", value):
        raise ValueError("invalid OCI digest")
    return value


def inspect(ref):
    raw = subprocess.check_output(["docker", "buildx", "imagetools", "inspect",
                                   "--raw", f"{IMAGE}@{digest(ref)}"])
    return json.loads(raw)


def describe(index, revision, baseline, fetch=inspect):
    if not re.fullmatch(r"[0-9a-f]{40}", revision) or not re.fullmatch(r"[0-9a-f]{64}", baseline):
        raise ValueError("invalid source or baseline")
    entries = fetch(digest(index))["manifests"]
    runnable, = [m for m in entries if m["platform"].get("os") == "linux"
                 and m["platform"].get("architecture") == "amd64"]
    platform = digest(runnable["digest"])
    evidence, = [m for m in entries if
                 m.get("annotations", {}).get("vnd.docker.reference.type") == "attestation-manifest"
                 and m["annotations"].get("vnd.docker.reference.digest") == platform]
    if len(entries) != 2:
        raise ValueError("unexpected manifests in emote index")
    layers = {}
    for layer in fetch(digest(evidence["digest"]))["layers"]:
        kind = PREDICATES.get(layer.get("annotations", {}).get("in-toto.io/predicate-type"))
        if kind:
            if kind in layers or layer["mediaType"] != "application/vnd.in-toto+json":
                raise ValueError("ambiguous attestation layer")
            layers[kind] = digest(layer["digest"])
    if layers.keys() != {"sbom", "provenance"}:
        raise ValueError("missing SBOM or provenance")
    return {"schema": "streamclone-emote-release-v1", "image": IMAGE, "index": index,
            "source": revision, "linux_amd64": platform, **layers, "baseline_sha256": baseline}


if __name__ == "__main__":
    print(json.dumps(describe(*sys.argv[1:]), separators=(",", ":"), sort_keys=True))
