"""Pin the local inputs of the production Compose project before deployment."""

import argparse
import hashlib
import hmac
import json
import os
import re
import stat
import subprocess
import sys
from pathlib import Path


COMPOSE_FILE = Path(__file__).resolve().with_name("compose.prod.yaml")
OPERATIONS_FILE = COMPOSE_FILE.with_name("operations.prod.compose.yaml")
JUPITER_REPORTS_FILE = COMPOSE_FILE.with_name("jupiter-research-report.prod.compose.yaml")
MARKET_FOLLOW_UP_FILE = COMPOSE_FILE.with_name("market-follow-up.prod.compose.yaml")
PROD_PROJECT = "tradingbot-prod"
SCHEMA_VERSION = "1"
SHA256 = re.compile(r"[0-9a-f]{64}")


class LockError(Exception):
    pass


def canonical(value):
    return (json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=True) + "\n").encode("ascii")


def compose_environment():
    environment = {
        name: value for name, value in os.environ.items()
        if not name.upper().startswith(("TRADINGBOT_", "COMPOSE_"))
    }
    environment["COMPOSE_PROFILES"] = ""
    return environment


def capture_docker(arguments, environment):
    try:
        result = subprocess.run(
            ["docker", *arguments], env=environment, check=True, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, timeout=30,
        )
    except (OSError, subprocess.SubprocessError):
        raise LockError("could not read local production Compose configuration") from None
    return result.stdout


def docker_endpoint(environment):
    # A client cannot verify bytes the daemon would bind from a remote host.
    endpoint = environment.get("DOCKER_HOST") if not environment.get("DOCKER_CONTEXT") else None
    if not endpoint:
        endpoint = capture_docker(["context", "inspect", "--format", "{{.Endpoints.docker.Host}}"], environment).decode().strip()
    if not endpoint.startswith(("unix://", "npipe:////./pipe/")):
        raise LockError("production input locking requires a local Docker endpoint")
    return endpoint


def render_compose(env_file, environment, operations=False, jupiter_reports=False, market_follow_up=False):
    command = [
        "compose", "--project-name", PROD_PROJECT, "--env-file", str(env_file),
        "--file", str(COMPOSE_FILE),
    ]
    if operations:
        command.extend(("--file", str(OPERATIONS_FILE)))
    if jupiter_reports:
        command.extend(("--file", str(JUPITER_REPORTS_FILE)))
    if market_follow_up:
        command.extend(("--file", str(MARKET_FOLLOW_UP_FILE)))
    command.extend(("--profile", "live", "config", "--format", "json"))
    model = json.loads(capture_docker(command, environment))
    # Compose removes service env_file paths from the fully expanded model.
    sources = json.loads(capture_docker([*command, "--no-env-resolution"], environment))
    for service, config in sources["services"].items():
        if "env_file" in config:
            model["services"][service]["env_file"] = config["env_file"]
    return model


def hash_file(path):
    def identity(info):
        return info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns

    digest = hashlib.sha256()
    with path.open("rb") as source:
        before = os.fstat(source.fileno())
        if not stat.S_ISREG(before.st_mode):
            raise LockError("production input is not a regular file")
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(chunk)
        if identity(before) != identity(os.fstat(source.fileno())) or identity(before) != identity(path.stat()):
            raise LockError("production input changed while it was being checked")
    return digest.hexdigest()


def local_path(value):
    if not isinstance(value, str) or not Path(value).is_absolute():
        raise LockError("production Compose contains an unresolved local input path")
    return Path(value)


def path_input(path, archive=False):
    resolved = path.resolve(strict=True)
    result = {"path": str(path), "resolved": str(resolved)}
    if archive:
        if not resolved.is_dir():
            raise LockError("mutable production archive must be a directory")
        return {**result, "kind": "mutable_archive"}
    if resolved.is_file():
        return {**result, "kind": "file", "sha256": hash_file(resolved)}
    if not resolved.is_dir():
        raise LockError("production Compose input must be a regular file or directory")
    contents = []
    for entry in sorted(resolved.rglob("*")):
        relative = entry.relative_to(resolved).as_posix()
        attributes = getattr(entry.lstat(), "st_file_attributes", 0)
        if entry.is_symlink() or attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT:
            raise LockError("protected production mount contains a linked directory entry")
        if entry.is_file():
            contents.append([relative, hash_file(entry)])
        elif entry.is_dir():
            contents.append([relative, "directory"])
        else:
            raise LockError("protected production mount contains a nonregular entry")
    return {**result, "kind": "directory", "contents": contents}


def model_inputs(model):
    services = model.get("services")
    if not isinstance(services, dict) or not services:
        raise LockError("rendered production Compose configuration has no services")
    inputs = {}
    for name, service in sorted(services.items()):
        for mount in service.get("volumes", []):
            if mount.get("type") == "bind":
                target = mount["target"]
                archive = target == "/archive" and mount.get("read_only") is True
                inputs[f"bind:{name}:{target}"] = path_input(local_path(mount["source"]), archive=archive)
        for index, env_file in enumerate(service.get("env_file", [])):
            filename = env_file if isinstance(env_file, str) else env_file["path"]
            inputs[f"dotenv:{name}:{index}"] = path_input(local_path(filename))
    for group in ("secrets", "configs"):
        for name, resource in sorted(model.get(group, {}).items()):
            if "file" not in resource:
                raise LockError("production Compose secret or config is not backed by a local file")
            inputs[f"{group}:{name}"] = path_input(local_path(resource["file"]))
    return inputs


def input_digest(env_file, operations=False, jupiter_reports=False, market_follow_up=False):
    environment = compose_environment()
    env_file = env_file.absolute()
    dotenv = path_input(env_file)
    compose = path_input(COMPOSE_FILE)
    overlays = {}
    if operations:
        overlays["operations_compose_file"] = OPERATIONS_FILE
    if jupiter_reports:
        overlays["jupiter_reports_compose_file"] = JUPITER_REPORTS_FILE
    if market_follow_up:
        overlays["market_follow_up_compose_file"] = MARKET_FOLLOW_UP_FILE
    overlay_inputs = {name: path_input(path) for name, path in overlays.items()}
    endpoint = docker_endpoint(environment)
    model = render_compose(env_file, environment, operations, jupiter_reports, market_follow_up)
    inputs = model_inputs(model)
    if (path_input(env_file) != dotenv or path_input(COMPOSE_FILE) != compose
            or any(path_input(path) != overlay_inputs[name] for name, path in overlays.items())):
        raise LockError("production Compose sources changed while they were being checked")
    locked_inputs = {
        "docker_endpoint": endpoint,
        "dotenv": dotenv,
        "compose_file": compose,
        "compose_model": model,
        "mounted_inputs": inputs,
    }
    locked_inputs.update(overlay_inputs)
    return hashlib.sha256(canonical(locked_inputs)).hexdigest()


def make_lock(env_file, destination, operations=False, jupiter_reports=False, market_follow_up=False):
    digest = input_digest(env_file, operations, jupiter_reports, market_follow_up)
    manifest = canonical({"schema_version": SCHEMA_VERSION, "inputs_sha256": digest})
    if destination.exists():
        raise LockError("production configuration lock output must be a new file")
    descriptor = os.open(destination, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
    with os.fdopen(descriptor, "wb") as output:
        output.write(manifest)
        output.flush()
        os.fsync(output.fileno())
    # The outer digest is the operator's pin. Per-input hashes never leave memory.
    print(hashlib.sha256(manifest).hexdigest())


def verify_lock(env_file, manifest_path, expected, operations=False, jupiter_reports=False, market_follow_up=False):
    expected = expected.lower()
    if not SHA256.fullmatch(expected):
        raise LockError("production configuration lock requires an external SHA-256 pin")
    if not manifest_path.is_file():
        raise LockError("production configuration lock file is unavailable")
    with manifest_path.open("rb") as source:
        raw = source.read(513)
    if len(raw) > 512 or not hmac.compare_digest(hashlib.sha256(raw).hexdigest(), expected):
        raise LockError("production configuration lock does not match the approved SHA-256")
    manifest = json.loads(raw)
    if not isinstance(manifest, dict) or set(manifest) != {"schema_version", "inputs_sha256"} or manifest["schema_version"] != SCHEMA_VERSION:
        raise LockError("invalid production configuration lock schema")
    if not isinstance(manifest["inputs_sha256"], str) or not SHA256.fullmatch(manifest["inputs_sha256"]) or canonical(manifest) != raw:
        raise LockError("invalid production configuration lock encoding")
    if not hmac.compare_digest(manifest["inputs_sha256"], input_digest(env_file, operations, jupiter_reports, market_follow_up)):
        raise LockError("production configuration inputs changed after approval")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_subparsers(dest="action", required=True)
    make = actions.add_parser("make")
    make.add_argument("--env-file", required=True, type=Path)
    make.add_argument("--out", required=True, type=Path)
    verify = actions.add_parser("verify")
    verify.add_argument("--env-file", required=True, type=Path)
    verify.add_argument("--lock", required=True, type=Path)
    verify.add_argument("--expected-sha256", required=True)
    for action in (make, verify):
        action.add_argument("--operations", action="store_true", help="include the production operations Compose overlay")
        action.add_argument("--jupiter-reports", action="store_true", help="include the Jupiter report reader and its file credential")
        action.add_argument("--market-follow-up", action="store_true", help="include the market follow-up Compose overlay")
    args = parser.parse_args()
    if args.jupiter_reports and not args.operations:
        parser.error("--jupiter-reports requires --operations")
    try:
        if args.action == "make":
            make_lock(args.env_file, args.out, args.operations, args.jupiter_reports, args.market_follow_up)
        else:
            verify_lock(args.env_file, args.lock, args.expected_sha256, args.operations, args.jupiter_reports, args.market_follow_up)
    except LockError as error:
        print(error, file=sys.stderr)
        return 1
    except (OSError, ValueError, UnicodeError, KeyError, TypeError, AttributeError, RuntimeError):
        # Docker diagnostics and OS errors can include the protected sources.
        print("could not verify or create the production configuration lock", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
