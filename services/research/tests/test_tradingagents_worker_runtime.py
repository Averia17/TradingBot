import hashlib
import json
import subprocess
from types import SimpleNamespace

import pytest

from tradingbot import tradingagents_worker_runtime as runtime
from tradingbot.upstream import TRADING_AGENTS_URL, UpstreamError


@pytest.fixture
def checkout(tmp_path, monkeypatch):
    source = tmp_path / "vendor" / "trading-agents-worker-1.0.1"
    source.mkdir(parents=True)

    def git(*args):
        return subprocess.check_output(["git", "-C", str(source), *args], text=True).strip()

    git("init", "--quiet")
    git("remote", "add", "upstream", TRADING_AGENTS_URL)
    (source / "package.json").write_text(
        '{"name":"tradingagents","version":"1.0.1","type":"module"}\n', encoding="utf-8"
    )
    package_lock = b'{"lockfileVersion":3}\n'
    (source / "package-lock.json").write_bytes(package_lock)
    (source / ".gitignore").write_text("node_modules/\ndist/\n", encoding="utf-8")
    git("add", ".")
    git(
        "-c",
        "user.name=fixture",
        "-c",
        "user.email=fixture@example.invalid",
        "commit",
        "-qm",
        "fixture",
    )
    git("switch", "--quiet", "--detach")
    lock = {
        "repository": TRADING_AGENTS_URL,
        "ref": "v1.0.1",
        "source_commit": git("rev-parse", "HEAD"),
        "package_lock_sha256": hashlib.sha256(package_lock).hexdigest(),
    }
    monkeypatch.setattr(runtime, "_lock", lambda: lock)
    return source, lock


def test_worker_runtime_checks_source_and_build_before_returning_provenance(
    tmp_path, checkout, monkeypatch
):
    source, lock = checkout
    with pytest.raises(UpstreamError, match="build is missing"):
        runtime.verify_worker_runtime(tmp_path)

    dist = source / "dist"
    for path in (
        "cli/main.js",
        "compute/portfolio.js",
        "compute/risk.js",
        "engine/engine.js",
        "tools/index.js",
        "contracts/limits.js",
        "models/providers.js",
    ):
        entry = dist / path
        entry.parent.mkdir(parents=True, exist_ok=True)
        entry.write_text("export {}", encoding="utf-8")
    zod = source / "node_modules" / "zod"
    zod.mkdir(parents=True)
    (zod / "package.json").write_text("{}", encoding="utf-8")
    stamp = runtime._stamp_identity(lock, dist)
    (dist / ".tradingbot-build.json").write_text(json.dumps(stamp), encoding="utf-8")
    node = tmp_path / "node"
    monkeypatch.setattr(runtime, "_node", lambda: (node, "22.14.0"))
    verified = runtime.verify_worker_runtime(tmp_path)
    assert verified.source == source
    assert verified.version == "1.0.1"
    assert verified.commit == lock["source_commit"]
    assert verified.package_lock_sha256 == lock["package_lock_sha256"]
    assert verified.node == node
    assert verified.node_version == "22.14.0"
    assert verified.compiled_dist_sha256 == stamp["compiled_dist_sha256"]

    module = dist / "engine/engine.js"
    module.write_text("export const modified = true", encoding="utf-8")
    with pytest.raises(UpstreamError, match="compiled dist differs"):
        runtime.verify_worker_runtime(tmp_path)

    (source / "outside-build").touch()
    with pytest.raises(UpstreamError, match="dirty"):
        runtime.verify_worker_runtime(tmp_path)


def test_worker_runtime_refuses_mismatched_tracked_package_lock(tmp_path, checkout):
    _, lock = checkout
    lock["package_lock_sha256"] = "0" * 64
    with pytest.raises(UpstreamError, match="package metadata differs"):
        runtime.verify_worker_runtime(tmp_path)


@pytest.fixture
def releases(tmp_path, monkeypatch):
    remote = tmp_path / "official"
    remote.mkdir()

    def git(*args):
        return subprocess.check_output(["git", "-C", str(remote), *args], text=True).strip()

    git("init", "--quiet")
    git("config", "--local", "user.name", "fixture")
    git("config", "--local", "user.email", "fixture@example.invalid")
    versions = {}
    for version in ("1.0.1", "1.1.0"):
        metadata = {"name": "tradingagents", "type": "module", "version": version}
        (remote / "package.json").write_text(json.dumps(metadata), encoding="utf-8")
        package_lock = json.dumps({"lockfileVersion": 3, **metadata}).encode()
        (remote / "package-lock.json").write_bytes(package_lock)
        git("add", ".")
        git("commit", "-qm", version)
        git("tag", "-a", f"v{version}", "-m", version)
        versions[f"v{version}"] = {
            "repository": remote.as_uri(),
            "ref": f"v{version}",
            "source_commit": git("rev-parse", "HEAD"),
            "package_lock_sha256": hashlib.sha256(package_lock).hexdigest(),
        }
    root = tmp_path / "bot"
    package_dir = root / "tradingbot"
    package_dir.mkdir(parents=True)
    lock_path = package_dir / "tradingagents_worker_lock.json"
    lock_path.write_text(json.dumps(versions["v1.0.1"]) + "\n", encoding="utf-8")
    monkeypatch.setattr(runtime, "_lock", lambda: json.loads(lock_path.read_bytes()))
    monkeypatch.setattr(runtime, "latest_release", lambda _: "v1.1.0")
    return root, lock_path, versions


def test_release_check_reads_exact_tag_and_package_lock_without_installing(releases):
    root, path, versions = releases
    original = path.read_bytes()
    candidate = versions["v1.1.0"]
    check = runtime.check_worker_release()
    assert check["current"] == "v1.0.1"
    assert check["latest"] == "v1.1.0"
    assert check["candidate_commit"] == candidate["source_commit"]
    assert check["package_lock_sha256"] == candidate["package_lock_sha256"]
    assert check["update_available"]
    assert not (root / "vendor").exists()
    assert path.read_bytes() == original

    with pytest.raises(UpstreamError, match="expected commit"):
        runtime.check_worker_release("v1.1.0", expected_commit="a" * 40)


@pytest.mark.parametrize("fail_gate", [False, True])
def test_worker_runtime_update_promotes_only_after_compatibility_checks(
    releases, monkeypatch, fail_gate
):
    root, path, versions = releases
    original = path.read_bytes()
    candidate = versions["v1.1.0"]
    source = root / "vendor" / "trading-agents-worker-1.1.0"

    def install(project, lock):
        assert project == root and lock == candidate
        assert path.read_bytes() == original
        return SimpleNamespace(source=source, compiled_dist_sha256="f" * 64)

    monkeypatch.setattr(runtime, "_install", install)
    monkeypatch.setattr(runtime, "_verify_runtime", lambda *_: None)

    def run(args, cwd):
        assert cwd == root
        if "pytest" in args:
            assert json.loads(path.read_bytes()) == candidate
            if fail_gate:
                raise UpstreamError("fixture gate failed")

    if fail_gate:
        with pytest.raises(UpstreamError, match="previous lock restored"):
            runtime.update_worker_runtime(root, run=run)
        assert path.read_bytes() == original
    else:
        result = runtime.update_worker_runtime(root, run=run)
        assert result["status"] == "promoted"
        assert result["source_commit"] == candidate["source_commit"]
        assert json.loads(path.read_bytes()) == candidate
