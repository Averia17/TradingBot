import subprocess
import sys

import pytest
from service import cli

from tradingbot import market_publication_schedule as schedule


@pytest.mark.parametrize("first_result", [0, 2])
def test_schedule_waits_for_watchlist_then_retries_on_next_interval(tmp_path, monkeypatch, control_server, first_result):
    calls = []
    waits = []
    checks = []

    def respond(method, target, headers, _body):
        assert (method, target) == ("GET", "/v1/research/portfolio-watchlist/collection")
        assert headers.get("Authorization") == "Bearer " + "a" * 64
        assert not calls
        checks.append(target)
        if len(checks) == 1:
            return 503, {"error": "storage_unavailable"}
        return 200, {
            "schema_version": "1.0", "watchlist_revision": 1, "account_version": 1,
            "input_ref": "input.json", "identity_registry": {"ref": "registry.json", "sha256": "a" * 64},
            "securities": [],
        }

    token = tmp_path / "token"
    token.write_text("a" * 64, encoding="ascii")

    def run(command, *, check, timeout):
        calls.append(command)
        return subprocess.CompletedProcess(command, first_result if len(calls) == 1 else 0)

    def sleep(seconds):
        waits.append(seconds)
        if len(waits) == 3:
            raise SystemExit(0)

    monkeypatch.setattr(schedule.subprocess, "run", run)
    monkeypatch.setattr(schedule.time, "time", lambda: 56 * 60)
    monkeypatch.setattr(schedule.time, "sleep", sleep)
    with control_server(respond) as (origin, requests):
        monkeypatch.setattr(schedule, "COMPOSE_WATCHLIST_ORIGIN", origin)
        result = cli(
            tmp_path, "--archive-root", tmp_path, "--watchlist-token-file", token,
            entrypoint=schedule.main,
        )

    assert result.returncode == 0
    expected = [
        sys.executable, "-m", "tradingbot.publish_research_market",
        "--archive-root", str(tmp_path.resolve()), "--watchlist-api", origin,
        "--watchlist-token-file", str(token),
    ]
    assert calls == [expected, expected]
    assert len(requests) == 2
    assert waits == [2, 3540, 3540]
