import subprocess
import sys

import pytest
from service import cli

from tradingbot import market_publication_schedule as schedule


@pytest.mark.parametrize("paper_result", [0, 2])
def test_once_publishes_both_archives_even_if_paper_fails(tmp_path, monkeypatch, paper_result):
    calls = []

    def run(command, *, check, timeout):
        calls.append(command)
        status = paper_result if "--watchlist-api" in command else 0
        return subprocess.CompletedProcess(command, status)

    monkeypatch.setattr(schedule.subprocess, "run", run)
    result = cli(
        tmp_path, "--once", "--archive-root", tmp_path, "--watchlist-token-file", tmp_path / "token",
        "--portfolio-descriptor", "prod.json", "--portfolio-registry-ref", "registry.json",
        "--portfolio-registry-sha256", "a" * 64, "--portfolio-watchlist", "NVDA=xnas-nvda",
        entrypoint=schedule.main,
    )

    assert result.returncode == int(paper_result != 0)
    assert len(calls) == 2
    for call in calls:
        assert call[:3] == [sys.executable, "-m", "tradingbot.publish_research_market"]
    assert calls[0][calls[0].index("--watchlist-api") + 1] == "http://trading-api:8080"
    assert calls[1][calls[1].index("--descriptor") + 1] == str(tmp_path / "prod.json")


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
        "--portfolio-descriptor", "prod.json", "--portfolio-registry-ref", "registry.json",
        "--portfolio-registry-sha256", "a" * 64, "--portfolio-watchlist", "NVDA=xnas-nvda",
        entrypoint=schedule.main,
    )

    assert result.returncode == 0
    assert len(calls) == 4
    assert waits == [3540, 3540]
