"""Exercise the real upstream CLI with a scripted model in a network-isolated container."""

import argparse
import hashlib
import json
import os
import subprocess
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Thread

MODEL = "tradingbot-scripted"
PROMPT = "Read the offline snapshot. NVDA closing price was USD 123.45. Report only that fact."
ANSWER = "NVDA closed at USD 123.45 in the supplied offline snapshot."


class ScriptedModel(BaseHTTPRequestHandler):
    def log_message(self, _format, *_args):
        pass

    def _respond(self, media_type, contents):
        data = contents.encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", media_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path != "/v1/models":
            self.send_error(404)
            return
        self._respond(
            "application/json",
            json.dumps(
                {
                    "data": [{"id": MODEL, "max_model_len": 131072}],
                }
            ),
        )

    def do_POST(self):
        if self.path != "/v1/chat/completions":
            self.send_error(404)
            return
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.requests.append(request)
        chunk = {"id": "fixture", "object": "chat.completion.chunk", "created": 0, "model": MODEL}
        chunks = [
            chunk
            | {
                "choices": [
                    {
                        "index": 0,
                        "delta": {"role": "assistant", "content": ANSWER},
                        "finish_reason": None,
                    }
                ]
            },
            chunk | {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]},
            chunk
            | {
                "choices": [],
                "usage": {
                    "prompt_tokens": 55,
                    "completion_tokens": 12,
                    "total_tokens": 67,
                },
            },
        ]
        stream = "".join(f"data: {json.dumps(part)}\n\n" for part in chunks)
        self._respond("text/event-stream", stream + "data: [DONE]\n\n")


def check(binary_path: Path, version: str, commit: str, digest: str) -> None:
    binary = binary_path.resolve(strict=True)
    with binary.open("rb") as asset:
        if hashlib.file_digest(asset, "sha256").hexdigest() != digest:
            raise ValueError("CLI asset does not match the expected SHA-256")
    with (
        TemporaryDirectory(prefix="tradingbot-cli-test-") as temporary,
        HTTPServer(
            ("127.0.0.1", 0),
            ScriptedModel,
        ) as server,
    ):
        root = Path(temporary)
        output = root / "report"
        model = f"openai-compatible/{MODEL}"
        environment = {
            "PATH": os.defpath,
            "HOME": temporary,
            "TRADINGAGENTS_BASE_URL": f"http://127.0.0.1:{server.server_port}/v1",
        }
        if "PYTHONPATH" in os.environ:
            environment["PYTHONPATH"] = os.environ["PYTHONPATH"]
        server.requests = []
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            subprocess.run(
                [
                    sys.executable,
                    "-B",
                    "-m",
                    "tradingbot",
                    "upstream-report",
                    "--binary",
                    str(binary),
                    "--model",
                    model,
                    "--prompt",
                    PROMPT,
                    "--output",
                    str(output),
                ],
                env=environment,
                cwd=root,
                check=True,
                timeout=45,
            )
        finally:
            server.shutdown()
            thread.join()

        report = json.loads((output / "report.json").read_text(encoding="utf-8"))
        provenance = report["provenance"]
        expected = {
            "upstream_version": version,
            "upstream_sha": commit,
            "binary_sha256": digest,
            "model": model,
            "event_schema_version": 1,
        }
        if (
            any(provenance.get(key) != value for key, value in expected.items())
            or not provenance.get("session_id")
            or not provenance.get("turn_id")
        ):
            raise RuntimeError(f"Unexpected release provenance: {provenance}")
        if (
            report["report_schema_version"] != "0.1"
            or report["report"] != ANSWER
            or report["sources"] != []
            or report["missing_citations"] != []
            or report["usage"]["inputTokens"] != 55
            or report["usage"]["outputTokens"] != 12
        ):
            raise RuntimeError(f"Unexpected scripted report: {report}")
        if len(server.requests) != 1:
            raise RuntimeError(f"Expected one model request, got {len(server.requests)}")
        request = server.requests[0]
        user_messages = [
            message["content"] for message in request["messages"] if message["role"] == "user"
        ]
        if request["model"] != MODEL or request["stream"] is not True or user_messages != [PROMPT]:
            raise RuntimeError("Scripted model received an unexpected request")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=Path)
    parser.add_argument("--version", required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--sha256", required=True)
    args = parser.parse_args()
    check(args.binary, args.version, args.commit, args.sha256)
    print(f"TradingAgents {args.version} passed the offline report smoke check")
