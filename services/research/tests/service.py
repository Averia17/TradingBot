import json
import os
import socket
import subprocess
import sys
import time
from contextlib import closing, contextmanager, redirect_stderr, redirect_stdout
from http.client import HTTPConnection
from io import StringIO
from pathlib import Path
from uuid import uuid4

import pytest

from tradingbot.cli import main

SERVICE = Path(__file__).resolve().parents[1]
ROOT = SERVICE.parents[1]
TESTDATA = Path(__file__).with_name("testdata")


def offline_environment(home, **overrides):
    env = {
        key: os.environ[key]
        for key in ("PATH", "SystemRoot", "WINDIR", "PATHEXT", "TMP", "TEMP", "TMPDIR")
        if key in os.environ
    }
    return env | {
        "HOME": str(home),
        "USERPROFILE": str(home),
        "TRADINGAGENTS_HOME": str(home),
        "PYTHONUTF8": "1",
        "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1",
        "NO_PROXY": "127.0.0.1,localhost",
    } | overrides


def cli(home, *args, entrypoint=None, **env):
    arguments = list(map(str, args))
    stdout = StringIO()
    stderr = StringIO()
    with pytest.MonkeyPatch.context() as patch:
        for key in os.environ.keys() - offline_environment(home).keys():
            if key.startswith(("TRADINGAGENTS_", "TRADINGBOT_RESEARCH_", "LANGCHAIN_", "LANGSMITH_")):
                patch.delenv(key)
        patch.setenv("TRADINGAGENTS_HOME", str(home))
        for key, value in env.items():
            patch.setenv(key, value)
        if entrypoint is not None:
            patch.setattr(sys, "argv", [entrypoint.__module__, *arguments])
        with redirect_stdout(stdout), redirect_stderr(stderr):
            try:
                code = main(arguments) if entrypoint is None else entrypoint()
            except SystemExit as result:
                code = result.code
    return subprocess.CompletedProcess(
        arguments, code, stdout.getvalue().encode(), stderr.getvalue().encode(),
    )


def request(port, path, body=None, *, token=None):
    headers = {"Authorization": f"Bearer {token}"} if token else {}
    with closing(HTTPConnection("127.0.0.1", port, timeout=5)) as conn:
        if body is None:
            conn.request("GET", path, headers=headers)
        else:
            conn.request("POST", path, json.dumps(body), headers | {"Content-Type": "application/json"})
        with conn.getresponse() as response:
            data = response.read()
            payload = json.loads(data) if response.headers.get_content_type() == "application/json" else data.decode(errors="replace")
            return response.status, payload


@contextmanager
def process(command, env=None):
    with subprocess.Popen(command, cwd=ROOT / "services/research", env=env) as child:
        try:
            yield child
        finally:
            if child.poll() is None:
                child.terminate()
            try:
                child.wait(timeout=5)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait(timeout=5)


def wait_for_resource(port, path, *children, timeout=45, token=None):
    deadline = time.monotonic() + timeout
    status = None
    while time.monotonic() < deadline:
        for child in children:
            assert child.poll() is None, f"service exited with {child.returncode}"
        try:
            status, body = request(port, path, token=token)
        except OSError:
            status = None
        if status == 200:
            return body
        time.sleep(0.05)
    pytest.fail(f"timed out waiting for {path} (last HTTP status: {status})")


def build_go_commands(tmp_path, *names):
    subprocess.run(
        ["go", "build", "-p=2", "-mod=readonly", "-o", str(tmp_path), *(f"./cmd/{name}" for name in names)],
        cwd=ROOT / "services/trading-api",
        check=True,
        timeout=180,
    )
    suffix = ".exe" if os.name == "nt" else ""
    return tuple(str(tmp_path / (name + suffix)) for name in names)


def build_go_command(tmp_path, name):
    executable, = build_go_commands(tmp_path, name)
    return executable


def paper_command(executable, policy, env, *arguments):
    result = subprocess.run(
        [executable, *arguments, "--policy", str(policy)],
        env=env,
        stdout=subprocess.PIPE,
        check=True,
        timeout=40,
    )
    return json.loads(result.stdout)


@contextmanager
def paper_runtime(accounts, jobs_dsn, accounts_dsn):
    if not accounts_dsn or jobs_dsn == accounts_dsn:
        pytest.fail("provide a distinct disposable Accounts database or schema")
    with (
        socket.socket(socket.AF_INET, socket.SOCK_STREAM) as api_listener,
        socket.socket(socket.AF_INET, socket.SOCK_STREAM) as accounts_listener,
    ):
        api_listener.bind(("127.0.0.1", 0))
        accounts_listener.bind(("127.0.0.1", 0))
        api_port = api_listener.getsockname()[1]
        accounts_port = accounts_listener.getsockname()[1]
    account_address = f"127.0.0.1:{accounts_port}"
    env = {key: value for key, value in os.environ.items() if not key.startswith("TRADINGBOT_")}
    env["TRADINGBOT_PAPER_INTERNAL_TOKEN"] = uuid4().hex
    account_env = env | {
        "TRADINGBOT_ACCOUNTS_DATABASE_URL": accounts_dsn,
        "TRADINGBOT_ACCOUNTS_OUTBOX_TOKEN": uuid4().hex,
    }
    with process([accounts, "--listen", account_address], account_env) as running:
        wait_for_resource(accounts_port, "/readyz", running)
        yield api_port, env | {
            "TRADINGBOT_DATABASE_URL": jobs_dsn,
            "TRADINGBOT_ACCOUNTS_URL": f"http://{account_address}",
            "TRADINGBOT_TRADING_API_URL": f"http://127.0.0.1:{api_port}",
        }
