"""Derive Jupiter research identity from the Trading API collection registry."""

import argparse
import hashlib
import json
import os
import tempfile
from pathlib import Path


def read_registry(root, reference):
    path = (root / reference["ref"]).resolve(strict=True)
    if not path.is_relative_to(root) or not path.is_file() or path.stat().st_size > 1 << 20:
        raise ValueError("invalid identity registry reference")
    raw = path.read_bytes()
    if hashlib.sha256(raw).hexdigest() != reference["sha256"]:
        raise ValueError("identity registry did not match its pin")
    registry = json.loads(raw.decode("utf-8-sig"))
    if registry["schema_version"] != "0.1" or not 1 <= len(registry["entries"]) <= 1000:
        raise ValueError("invalid identity registry document")
    return registry


def build_registry(root, canonical, settings):
    registry = read_registry(root, canonical)
    route_registries = {}
    for asset in settings["assets"]:
        identity = asset["identity"]
        reference = (identity["ref"], identity["sha256"])
        if reference not in route_registries:
            route_registries[reference] = read_registry(root, identity)["entries"]
        route_entries = route_registries[reference]
        for entry in registry["entries"]:
            if entry["security_id"] != identity["security_id"]:
                continue
            instruments = [row["instrument"] for row in route_entries
                           if row["security_id"] == entry["security_id"] and row["symbol"] == entry["symbol"]
                           and (row.get("instrument") or {}).get("instrument_id") == identity["instrument_id"]]
            if len(instruments) != 1 or instruments[0]["decimals"] != 8:
                raise ValueError(f"missing pinned Jupiter instrument for {entry['symbol']}")
            entry["instrument"] = instruments[0]
    return registry


def publish_registry(root, registry):
    raw = (json.dumps(registry, sort_keys=True, separators=(",", ":")) + "\n").encode("utf-8")
    digest = hashlib.sha256(raw).hexdigest()
    reference = {"ref": f"jupiter-research-registry-{digest}.json", "sha256": digest}
    target = root / reference["ref"]
    if target.exists():
        read_registry(root, reference)
        return reference
    descriptor, temporary = tempfile.mkstemp(dir=root)
    try:
        with os.fdopen(descriptor, "wb") as handle:
            handle.write(raw)
        os.replace(temporary, target)
    finally:
        Path(temporary).unlink(missing_ok=True)
    return reference


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive-root", type=Path, required=True)
    parser.add_argument("--registry-ref", required=True)
    parser.add_argument("--registry-sha256", required=True)
    parser.add_argument("--settings", type=Path, required=True)
    parser.add_argument("--output-settings", type=Path, required=True)
    args = parser.parse_args()
    try:
        root = args.archive_root.resolve(strict=True)
        settings = json.loads(args.settings.read_text(encoding="utf-8-sig"))
        canonical = {"ref": args.registry_ref, "sha256": args.registry_sha256}
        settings["research_identity_registry"] = publish_registry(root, build_registry(root, canonical, settings))
        with args.output_settings.open("x", encoding="utf-8") as handle:
            json.dump(settings, handle, indent=2)
            handle.write("\n")
    except (OSError, KeyError, TypeError, ValueError) as error:
        parser.exit(1, f"Could not derive the Jupiter research registry ({type(error).__name__}).\n")


if __name__ == "__main__":
    main()
