"""Read-only readiness and operational events for the research worker."""

import json
import logging
import os
from contextlib import contextmanager
from http.client import HTTPConnection, HTTPException, HTTPSConnection
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from threading import Thread
from urllib.parse import urlsplit

_LOG = logging.getLogger(__name__)
_ALERT_PATH = "/v1/operations/alerts"


def https_read_status(host: str, path: str, token: str = "") -> str:
    headers = {"Authorization": "Bearer " + token} if token else {}
    connection = HTTPSConnection(host, timeout=2)
    try:
        connection.request("GET", path, headers=headers)
        with connection.getresponse() as response:
            if response.status == 200:
                return "ok"
            return f"http_{response.status}"
    except (OSError, HTTPException):
        return "connection_failed"
    finally:
        connection.close()


class AlertReporter:
    def __init__(self) -> None:
        self._destination = None
        url = os.getenv("TRADINGBOT_ALERT_URL")
        if not url:
            return
        try:
            destination = urlsplit(url)
            _ = destination.port
            token = os.getenv("TRADINGBOT_ALERT_TOKEN", "")
            token_file = os.getenv("TRADINGBOT_ALERT_TOKEN_FILE")
            if token_file:
                if token:
                    raise ValueError
                with Path(token_file).open("rb") as source:
                    token = source.read(258).decode("ascii").strip()
            if (
                destination.scheme not in {"http", "https"} or not destination.hostname
                or destination.username is not None or destination.path != _ALERT_PATH
                or destination.query or destination.fragment or not 32 <= len(token) <= 256
                or any(not 33 <= ord(char) <= 126 for char in token)
            ):
                raise ValueError
        except (ValueError, OSError):
            _LOG.error("Invalid operations outbox configuration")
            return
        self._destination = destination
        self._token = token

    def send(self, code: str, reference: str) -> None:
        if self._destination is None:
            return
        target = self._destination
        connect = HTTPSConnection if target.scheme == "https" else HTTPConnection
        connection = connect(target.hostname, target.port, timeout=2.5)
        try:
            payload = json.dumps({
                "schema_version": "1", "source": "research-worker",
                "code": code, "reference": reference,
            })
            connection.request("POST", _ALERT_PATH, payload, {
                "Authorization": "Bearer " + self._token, "Content-Type": "application/json",
            })
            with connection.getresponse() as response:
                if response.status == 202:
                    return
        except (OSError, HTTPException):
            pass
        finally:
            connection.close()
        _LOG.error("Operations outbox did not confirm code=%s reference=%s", code, reference)


@contextmanager
def worker_readiness(check):
    listen = os.getenv("TRADINGBOT_RESEARCH_HEALTH_LISTEN")
    if not listen:
        yield
        return
    host, _, port = listen.rpartition(":")

    class ReadinessHandler(BaseHTTPRequestHandler):
        def setup(self):
            self.request.settimeout(1)
            super().setup()

        def log_message(self, _format, *_args):
            pass

        def do_GET(self):
            if self.path != "/readyz":
                self.send_error(404)
                return
            checks = check()
            body = json.dumps({"checks": checks}).encode()
            self.send_response(200 if all(value == "ok" for value in checks.values()) else 503)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    with HTTPServer((host, int(port)), ReadinessHandler) as server:
        thread = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.1}, daemon=True)
        thread.start()
        try:
            yield
        finally:
            server.shutdown()
            thread.join()
