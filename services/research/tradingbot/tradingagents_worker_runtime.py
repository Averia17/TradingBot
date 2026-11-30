"""Install the exact TradingAgents worker engine at build time and verify it at runtime."""

import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
from dataclasses import dataclass
from importlib.resources import files
from pathlib import Path

from tradingbot.upstream import TRADING_AGENTS_URL, UpstreamError, _exclusive, _git, _version

ADAPTER_CONTRACT = "tradingagents-worker/1"
_MIN_NODE_MAJOR = 22
_BUILT_ENTRY_POINTS = (
    "cli/main.js",
    "engine/engine.js",
    "tools/index.js",
    "contracts/limits.js",
    "models/providers.js",
)
_BUILD_STAMP = ".tradingbot-build.json"


@dataclass(frozen=True)
class WorkerRuntime:
    source: Path
    version: str
    commit: str
    package_lock_sha256: str
    node: Path
    node_version: str
    compiled_dist_sha256: str


def _lock() -> dict:
    lock = json.loads(files("tradingbot").joinpath("tradingagents_worker_lock.json").read_text())
    if (
        lock["repository"] != TRADING_AGENTS_URL
        or not re.fullmatch(r"[0-9a-f]{40}", lock["source_commit"])
        or not re.fullmatch(r"[0-9a-f]{64}", lock["package_lock_sha256"])
    ):
        raise UpstreamError("Invalid TradingAgents worker release lock")
    _version(lock["ref"])
    return lock


def _source(root: Path, lock: dict) -> Path:
    vendor = (root / "vendor").resolve()
    source = vendor / f"trading-agents-worker-{_version(lock['ref'])}"
    if source.resolve() != source:
        raise UpstreamError("TradingAgents worker checkout must be a local directory in vendor")
    return source


def _node() -> tuple[Path, str]:
    executable = shutil.which("node")
    if executable is None:
        raise UpstreamError("TradingAgents worker requires Node.js 22 or later")
    node = Path(executable).resolve()
    environment = {"SYSTEMROOT": os.environ["SYSTEMROOT"]} if os.name == "nt" else {}
    try:
        detected = subprocess.check_output(
            [str(node), "--version"], env=environment, text=True, timeout=10
        ).strip()
    except (OSError, subprocess.SubprocessError) as exc:
        raise UpstreamError("Could not check the TradingAgents worker Node.js version") from exc
    match = re.fullmatch(r"v(\d+)\.\d+\.\d+", detected)
    if match is None or int(match.group(1)) < _MIN_NODE_MAJOR:
        raise UpstreamError("TradingAgents worker requires Node.js 22 or later")
    return node, detected.removeprefix("v")


def _verify_source(source: Path, lock: dict, *, allow_empty: bool = False) -> bool:
    if not source.is_dir():
        raise UpstreamError("TradingAgents worker checkout is missing. Run the research bootstrap.")
    if Path(_git(source, "rev-parse", "--show-toplevel")).resolve() != source:
        raise UpstreamError("Expected an independent TradingAgents worker checkout")
    if _git(source, "remote", "get-url", "--all", "upstream") != lock["repository"]:
        raise UpstreamError("TradingAgents worker checkout has an unexpected upstream URL")
    if _git(source, "status", "--porcelain", "--untracked-files=all"):
        raise UpstreamError("Refusing a dirty TradingAgents worker checkout")
    head = _git(source, "rev-parse", "--verify", "--quiet", "HEAD", missing_ok=True)
    if not head and allow_empty and all(entry.name == ".git" for entry in source.iterdir()):
        return False
    if head != lock["source_commit"]:
        raise UpstreamError("TradingAgents worker HEAD differs from its release lock")
    try:
        metadata = json.loads((source / "package.json").read_text(encoding="utf-8"))
        package_lock = (source / "package-lock.json").read_bytes().replace(b"\r\n", b"\n")
    except (OSError, ValueError) as exc:
        raise UpstreamError("Could not read the pinned TradingAgents worker package") from exc
    if (
        metadata.get("name") != "tradingagents"
        or metadata.get("type") != "module"
        or metadata.get("version") != _version(lock["ref"])
        or hashlib.sha256(package_lock).hexdigest() != lock["package_lock_sha256"]
    ):
        raise UpstreamError("TradingAgents worker package metadata differs from its release lock")
    return True


def _compiled_dist_sha256(dist: Path) -> str:
    if dist.is_symlink() or dist.is_junction() or not dist.is_dir():
        raise UpstreamError("TradingAgents worker dist must be a local directory")

    def walk_error(exc):
        raise exc

    paths = []
    for directory, subdirectories, filenames in dist.walk(on_error=walk_error):
        for name in (*subdirectories, *filenames):
            path = directory / name
            if path.is_symlink() or path.is_junction():
                raise UpstreamError("TradingAgents worker dist contains a symlink or junction")
        for name in filenames:
            path = directory / name
            if path != dist / _BUILD_STAMP:
                paths.append(path)
    digest = hashlib.sha256()
    for path in sorted(paths, key=lambda entry: entry.relative_to(dist).as_posix()):
        if not path.is_file():
            raise UpstreamError("TradingAgents worker dist contains a non-file entry")
        digest.update(path.relative_to(dist).as_posix().encode("utf-8") + b"\x00")
        with path.open("rb") as handle:
            digest.update(hashlib.file_digest(handle, "sha256").digest())
    return digest.hexdigest()


def _stamp_identity(lock: dict, dist: Path) -> dict:
    return {
        "source_commit": lock["source_commit"],
        "package_lock_sha256": lock["package_lock_sha256"],
        "compiled_dist_sha256": _compiled_dist_sha256(dist),
    }


def verify_worker_runtime(root: Path | None = None) -> WorkerRuntime:
    lock = _lock()
    override = os.environ.get("TRADINGBOT_TRADINGAGENTS_SOURCE") if root is None else None
    source = (
        Path(override).resolve()
        if override
        else _source(root or Path(__file__).resolve().parents[1], lock)
    )
    _verify_source(source, lock)
    dist = source / "dist"
    if not (source / "node_modules" / "zod" / "package.json").is_file() or any(
        not (dist / entry).is_file() for entry in _BUILT_ENTRY_POINTS
    ):
        raise UpstreamError(
            "TradingAgents worker build is missing or incomplete. Run the research bootstrap."
        )
    try:
        expected = _stamp_identity(lock, dist)
        stamp = json.loads((dist / _BUILD_STAMP).read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise UpstreamError(
            "TradingAgents worker build could not be verified. Run the research bootstrap."
        ) from exc
    if stamp != expected:
        raise UpstreamError(
            "TradingAgents worker compiled dist differs from its build stamp. Run the research bootstrap."
        )
    node, node_version = _node()
    return WorkerRuntime(
        source,
        _version(lock["ref"]),
        lock["source_commit"],
        lock["package_lock_sha256"],
        node,
        node_version,
        expected["compiled_dist_sha256"],
    )


def install_worker_runtime(root: Path) -> WorkerRuntime:
    lock = _lock()
    _node()
    npm = shutil.which("npm.cmd" if os.name == "nt" else "npm")
    if npm is None:
        raise UpstreamError("TradingAgents worker bootstrap requires npm")
    source = _source(root, lock)
    with _exclusive(root):
        if not source.exists():
            source.mkdir(parents=True)
            _git(source, "init")
            _git(source, "remote", "add", "upstream", lock["repository"])
        if not _verify_source(source, lock, allow_empty=True):
            _git(
                source,
                "fetch",
                "--depth",
                "1",
                "--no-tags",
                "upstream",
                f"refs/tags/{lock['ref']}",
                timeout=60,
            )
            if _git(source, "rev-parse", "FETCH_HEAD^{commit}") != lock["source_commit"]:
                raise UpstreamError(
                    "TradingAgents worker release tag does not match the pinned commit"
                )
            _git(source, "switch", "--no-overwrite-ignore", "--detach", lock["source_commit"])
            _verify_source(source, lock)
        dist = source / "dist"
        modules = source / "node_modules"
        if any(path.is_symlink() or path.is_junction() for path in (dist, modules)):
            raise UpstreamError("TradingAgents worker build directories must be local")
        stamp = dist / _BUILD_STAMP
        stamp.unlink(missing_ok=True)
        try:
            subprocess.run(
                [npm, "ci", "--ignore-scripts", "--no-audit", "--no-fund"],
                cwd=source,
                check=True,
                timeout=300,
            )
            subprocess.run([npm, "run", "build"], cwd=source, check=True, timeout=90)
            subprocess.run(
                [npm, "prune", "--omit=dev", "--ignore-scripts", "--no-audit", "--no-fund"],
                cwd=source,
                check=True,
                timeout=120,
            )
        except (OSError, subprocess.SubprocessError) as exc:
            raise UpstreamError(
                "Could not install or compile the pinned TradingAgents worker package"
            ) from exc
        stamp.write_text(json.dumps(_stamp_identity(lock, dist)) + "\n", encoding="utf-8")
        return verify_worker_runtime(root)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("install", "verify"))
    parser.add_argument("--root", type=Path)
    args = parser.parse_args()
    try:
        runtime = (
            install_worker_runtime(args.root or Path(__file__).resolve().parents[1])
            if args.command == "install"
            else verify_worker_runtime(args.root)
        )
    except UpstreamError as exc:
        parser.exit(2, f"TradingAgents worker unavailable: {exc}\n")
    print(
        json.dumps(
            {
                "source": str(runtime.source),
                "version": runtime.version,
                "commit": runtime.commit,
                "package_lock_sha256": runtime.package_lock_sha256,
                "node_version": runtime.node_version,
                "compiled_dist_sha256": runtime.compiled_dist_sha256,
            }
        )
    )


if __name__ == "__main__":
    main()
