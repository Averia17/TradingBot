import json
import subprocess

import pytest

from tradingbot import upstream
from tradingbot.upstream import (
    UpstreamError,
    bootstrap,
    update,
    verify,
)


def git(path, *args):
    return subprocess.check_output(["git", "-C", str(path), *args], text=True).strip()


@pytest.fixture
def project(tmp_path, monkeypatch):
    remote = tmp_path / "official"
    remote.mkdir()
    git(remote, "init", "-q")
    git(remote, "config", "user.email", "fixture@example.invalid")
    git(remote, "config", "user.name", "Fixture")
    for version in ("1.230.0", "1.231.0"):
        (remote / "pyproject.toml").write_text(
            f'[project]\nname = "nautilus_trader"\nversion = "{version}"\n', encoding="utf-8"
        )
        git(remote, "add", ".")
        git(remote, "commit", "-qm", version)
        git(remote, "tag", "-a", f"v{version}", "-m", version)
    root = tmp_path / "bot"
    root.mkdir()
    (root / "pyproject.toml").write_text(
        '[project]\ndependencies = ["nautilus_trader==1.230.0"]\n', encoding="utf-8"
    )
    (root / "uv.lock").write_bytes(b"original lock\r\n")
    manifest = {
        "repositories": [
            {
                "name": "nautilus-trader",
                "url": remote.as_uri(),
                "ref": "v1.230.0",
                "source_commit": git(remote, "rev-parse", "v1.230.0^{commit}"),
                "distribution": "nautilus_trader",
                "patches": [],
            }
        ],
    }
    (root / "upstream.lock.json").write_text(json.dumps(manifest), encoding="utf-8")
    monkeypatch.setitem(upstream.EXPECTED_URLS, "nautilus-trader", remote.as_uri())
    bootstrap(root)
    return root, remote


def test_bootstrap_is_clean_detached_exact_and_repeatable(project):
    root, _ = project
    bootstrap(root)
    assert verify(root)[0]["ref"] == "v1.230.0"
    assert not git(root / "vendor/nautilus-trader", "status", "--porcelain")
    assert git(root / "vendor/nautilus-trader", "branch", "--show-current") == ""


def test_bootstrap_fetches_tag_when_release_branch_has_the_same_name(tmp_path, monkeypatch):
    remote = tmp_path / "remote"
    remote.mkdir()
    git(remote, "init", "-q")
    git(remote, "config", "user.email", "fixture@example.invalid")
    git(remote, "config", "user.name", "Fixture")
    (remote / "file.txt").write_text("release", encoding="utf-8")
    git(remote, "add", ".")
    git(remote, "commit", "-qm", "tag commit")
    git(remote, "tag", "-a", "v1.230.0", "-m", "release")
    tagged_commit = git(remote, "rev-parse", "HEAD")
    git(remote, "switch", "-c", "v1.230.0")
    (remote / "file.txt").write_text("branch moved", encoding="utf-8")
    git(remote, "commit", "-qam", "branch commit")
    root = tmp_path / "bot"
    root.mkdir()
    monkeypatch.setitem(upstream.EXPECTED_URLS, "nautilus-trader", remote.as_uri())
    (root / "upstream.lock.json").write_text(
        json.dumps(
            {
                "repositories": [
                    {
                        "name": "nautilus-trader",
                        "url": remote.as_uri(),
                        "ref": "v1.230.0",
                        "source_commit": tagged_commit,
                        "patches": [],
                    }
                ]
            }
        ),
        encoding="utf-8",
    )
    bootstrap(root)
    assert git(root / "vendor/nautilus-trader", "rev-parse", "HEAD") == tagged_commit


@pytest.mark.parametrize("has_user_file", [False, True])
def test_bootstrap_resumes_empty_partial_checkout_but_preserves_user_files(project, has_user_file):
    original, remote = project
    root = original.parent / "resume"
    root.mkdir()
    (root / "upstream.lock.json").write_bytes((original / "upstream.lock.json").read_bytes())
    checkout = root / "vendor" / "nautilus-trader"
    checkout.mkdir(parents=True)
    git(checkout, "init", "-q")
    git(checkout, "remote", "add", "upstream", remote.as_uri())
    if has_user_file:
        (checkout / ".git" / "info" / "exclude").write_text("local.txt\n", encoding="utf-8")
        (checkout / "local.txt").write_bytes(b"local ignored data")
        with pytest.raises(UpstreamError, match="contains files"):
            bootstrap(root)
        assert (checkout / "local.txt").read_bytes() == b"local ignored data"
    else:
        bootstrap(root)
        verify(root)


def test_dirty_checkout_refuses_update_without_discarding_files(project):
    root, _ = project
    checkout = root / "vendor/nautilus-trader"
    (checkout / "my-work.txt").write_text("do not discard", encoding="utf-8")
    before = git(checkout, "rev-parse", "HEAD")
    with pytest.raises(UpstreamError, match="dirty"):
        update(root, "nautilus-trader", "v1.231.0", run=lambda *_: None)
    assert git(checkout, "rev-parse", "HEAD") == before
    assert (checkout / "my-work.txt").read_text() == "do not discard"


def test_wrong_remote_and_unlocked_head_refused(project):
    root, remote = project
    checkout = root / "vendor/nautilus-trader"
    git(checkout, "remote", "set-url", "upstream", "https://example.invalid/repo.git")
    with pytest.raises(UpstreamError, match="remote"):
        verify(root)
    git(checkout, "remote", "set-url", "upstream", remote.as_uri())
    git(checkout, "fetch", "--depth", "1", "upstream", "refs/tags/v1.231.0")
    git(checkout, "switch", "--detach", "FETCH_HEAD^{commit}")
    with pytest.raises(UpstreamError, match="HEAD"):
        verify(root)


def test_success_promotes_annotated_tag_only_after_gates(project):
    root, remote = project
    observed = []
    commit = git(remote, "rev-parse", "v1.231.0^{commit}")

    def run(args, cwd):
        observed.append(args)
        if args[1] == "lock":
            (root / "uv.lock").write_bytes(b"candidate lock")
        if "pytest" in args:
            # Offline worker tests verify the lock against the checkout.
            assert verify(cwd)[0]["source_commit"] == commit
            assert not (root / "runtime/upstream-updates").exists()

    result = update(root, "nautilus-trader", "v1.231.0", run=run)
    manifest = json.loads((root / "upstream.lock.json").read_text())
    assert result["status"] == "promoted"
    assert manifest["repositories"][0]["source_commit"] == commit
    assert manifest["repositories"][0]["ref"] == "v1.231.0"
    assert "nautilus_trader==1.231.0" in (root / "pyproject.toml").read_text()
    assert git(root / "vendor/nautilus-trader", "rev-parse", "HEAD") == commit
    assert ["uv", "sync", "--frozen", "--extra", "evaluation"] in observed
    assert any("pytest" in args for args in observed)
    verify(root)


def test_official_source_cannot_be_replaced_in_manifest(project):
    root, _ = project
    manifest = json.loads((root / "upstream.lock.json").read_text())
    manifest["repositories"][0]["url"] = "https://github.com/example/fork.git"
    (root / "upstream.lock.json").write_text(json.dumps(manifest), encoding="utf-8")
    with pytest.raises(UpstreamError, match="official"):
        verify(root)


def test_ignored_user_file_is_not_overwritten_by_new_tracked_file(project):
    root, remote = project
    (remote / "pyproject.toml").write_text(
        '[project]\nname="nautilus_trader"\nversion="1.232.0"\n', encoding="utf-8"
    )
    (remote / ".gitignore").write_text("local.txt\n", encoding="utf-8")
    git(remote, "add", ".gitignore", "pyproject.toml")
    git(remote, "commit", "-qm", "ignore local files")
    git(remote, "tag", "v1.232.0")
    update(root, "nautilus-trader", "v1.232.0", run=lambda *_: None)
    checkout = root / "vendor/nautilus-trader"
    (checkout / "local.txt").write_bytes(b"my private local data")
    (remote / "local.txt").write_bytes(b"new upstream file")
    (remote / "pyproject.toml").write_text(
        '[project]\nname="nautilus_trader"\nversion="1.233.0"\n', encoding="utf-8"
    )
    git(remote, "add", "-f", "local.txt")
    git(remote, "add", "pyproject.toml")
    git(remote, "commit", "-qm", "track local files")
    git(remote, "tag", "v1.233.0")
    with pytest.raises(UpstreamError, match="restored"):
        update(root, "nautilus-trader", "v1.233.0", run=lambda *_: None)
    assert (checkout / "local.txt").read_bytes() == b"my private local data"
    verify(root)


def test_expected_commit_refuses_different_candidate(project):
    root, _ = project
    with pytest.raises(UpstreamError, match="expected commit"):
        update(root, "nautilus-trader", "v1.231.0", expected_commit="a" * 40, run=lambda *_: None)
    verify(root)


@pytest.mark.parametrize("failure", ["lock", "sync", "pytest"])
def test_failure_restores_head_files_and_dependencies(project, failure):
    root, _ = project
    paths = [root / p for p in ("pyproject.toml", "uv.lock", "upstream.lock.json")]
    before = {p: p.read_bytes() for p in paths}
    checkout = root / "vendor/nautilus-trader"
    head = git(checkout, "rev-parse", "HEAD")
    calls = []
    failed = False

    def run(args, cwd):
        nonlocal failed
        calls.append(args)
        if args[1] == "lock":
            (root / "uv.lock").write_bytes(b"new partially generated lock")
        if failure in args and not failed:
            failed = True
            raise UpstreamError("candidate failed")

    with pytest.raises(UpstreamError, match="restored"):
        update(root, "nautilus-trader", "v1.231.0", run=run)
    assert {p: p.read_bytes() for p in paths} == before
    assert git(checkout, "rev-parse", "HEAD") == head
    assert calls[-2] == ["uv", "sync", "--frozen", "--extra", "evaluation"]
    assert calls[-1] == ["uv", "pip", "check"]


def test_rollback_install_failure_is_reported(project):
    root, _ = project

    def run(args, cwd):
        raise UpstreamError("install failed")

    with pytest.raises(UpstreamError, match="environment restoration failed"):
        update(root, "nautilus-trader", "v1.231.0", run=run)
    verify(root)


def test_retagged_same_release_is_refused(project):
    root, remote = project
    git(remote, "tag", "-fa", "v1.230.0", "-m", "retag")
    with pytest.raises(UpstreamError, match="changed commit"):
        update(root, "nautilus-trader", "v1.230.0", run=lambda *_: None)
    verify(root)


def test_concurrent_update_is_refused(project):
    root, _ = project
    (root / ".upstream-update.lock").write_text("123", encoding="utf-8")
    with pytest.raises(UpstreamError, match="already"):
        update(root, "nautilus-trader", "v1.231.0", run=lambda *_: None)


@pytest.mark.parametrize("tag", ["main", "v1.231.0rc1", "../../bad", "v1.231.0;whoami"])
def test_only_stable_version_tags_can_be_promoted(project, tag):
    root, _ = project
    with pytest.raises(UpstreamError, match="stable"):
        update(root, "nautilus-trader", tag, run=lambda *_: None)
