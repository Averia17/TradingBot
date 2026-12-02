import json
from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
from pathlib import Path
from subprocess import CompletedProcess

from tradingbot_evaluation.__main__ import main

TESTDATA = Path(__file__).with_name("testdata")


def command(*args):
    arguments = list(map(str, args))
    stdout = StringIO()
    stderr = StringIO()
    with redirect_stdout(stdout), redirect_stderr(stderr):
        try:
            code = main(arguments)
        except SystemExit as result:
            code = result.code
    return CompletedProcess(arguments, code, stdout.getvalue().encode(), stderr.getvalue().encode())


def output(*args):
    result = command(*args)
    assert result.returncode == 0, result.stderr.decode()
    return json.loads(result.stdout)


def replay_file(tmp_path, data):
    path = tmp_path / "replay.json"
    path.write_bytes(data)
    return path
