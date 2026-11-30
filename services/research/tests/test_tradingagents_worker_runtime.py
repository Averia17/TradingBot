import hashlib
import json
import subprocess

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
        "engine/engine.js",
        "tools/index.js",
        "contracts/limits.js",
        "models/providers.js",
    ):
        entry = dist / path
        entry.parent.mkdir(parents=True)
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


def test_compiled_dist_refuses_linked_files(tmp_path):
    dist = tmp_path / "dist"
    dist.mkdir()
    outside = tmp_path / "outside"
    outside.write_bytes(b"outside")
    try:
        (dist / "esm.js").symlink_to(outside)
    except OSError:
        pytest.skip("this Windows session cannot create symbolic links")
    with pytest.raises(UpstreamError, match="symlink or junction"):
        runtime._compiled_dist_sha256(dist)
