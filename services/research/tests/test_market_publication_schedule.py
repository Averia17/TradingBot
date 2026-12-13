import subprocess
import sys

import pytest
from service import cli

from tradingbot import market_publication_schedule as schedule


@pytest.mark.parametrize("publish_result", [0, 2])
def test_once_uses_only_trading_api_watchlist(tmp_path, monkeypatch, publish_result):
    calls = []

    def run(command, *, check, timeout):
        calls.append(command)
        return subprocess.CompletedProcess(command, publish_result)

    monkeypatch.setattr(schedule.subprocess, "run", run)
    result = cli(
        tmp_path, "--once", "--archive-root", tmp_path, "--watchlist-token-file", tmp_path / "token",
        entrypoint=schedule.main,
    )

    assert result.returncode == int(publish_result != 0)
    assert len(calls) == 1
    assert calls[0][:3] == [sys.executable, "-m", "tradingbot.publish_research_market"]
    assert calls[0][calls[0].index("--watchlist-api") + 1] == "http://market-watchlist-api:8080"
    assert "--watchlist" not in calls[0]


def test_schedule_waits_between_cycles(tmp_path, monkeypatch):
    calls = []
    waits = []

    def run(command, *, check, timeout):
        calls.append(command)
        return subprocess.CompletedProcess(command, 0)

    def sleep(seconds):
        waits.append(seconds)
        if len(waits) == 2:
            raise SystemExit(0)

    monkeypatch.setattr(schedule.subprocess, "run", run)
    monkeypatch.setattr(schedule.time, "time", lambda: 56 * 60)
    monkeypatch.setattr(schedule.time, "sleep", sleep)
    result = cli(
        tmp_path, "--archive-root", tmp_path, "--watchlist-token-file", tmp_path / "token",
        entrypoint=schedule.main,
    )

    assert result.returncode == 0
    assert len(calls) == 2
    assert waits == [3540, 3540]
