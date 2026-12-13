import json
from collections.abc import Callable
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread

import pytest
from langchain_core.language_models import SimpleChatModel
from langchain_core.messages import AIMessage
from langchain_core.outputs import ChatGeneration, ChatResult
from langchain_core.runnables import RunnableLambda

from tradingbot.contracts import IntentProposals


@contextmanager
def serve_http(handler):
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join(timeout=5)


@pytest.fixture
def model_server():
    requests = []
    answers = []

    class ModelHandler(BaseHTTPRequestHandler):
        def do_POST(self):
            if self.path != "/v1/chat/completions" or not answers:
                self.send_error(404)
                return
            requests.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
            answer = answers.pop(0)
            chunks = [
                {"choices": [{"index": 0, "delta": {"role": "assistant", "content": answer}}]},
                {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]},
                {"choices": [], "usage": {"prompt_tokens": 33, "completion_tokens": 17}},
            ]
            body = "".join(f"data: {json.dumps(chunk)}\n\n" for chunk in chunks)
            raw = (body + "data: [DONE]\n\n").encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def log_message(self, *_):
            pass

    with serve_http(ModelHandler) as origin:
        yield f"{origin}/v1", answers, requests


def model_config(root, url):
    path = root / "model.json"
    path.write_text(json.dumps({
        "llm_provider": "openai-compatible",
        "backend_url": url,
        "quick_think_llm": "gpt-fixture",
        "deep_think_llm": "gpt-fixture",
    }), encoding="utf-8")
    return path


@pytest.fixture
def control_server():
    @contextmanager
    def serve(respond):
        requests = []

        class ControlHandler(BaseHTTPRequestHandler):
            def exchange(self):
                content = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                record = self.command, self.path, dict(self.headers), content
                requests.append(record)
                status, payload = respond(*record)
                if status is None:
                    self.close_connection = True
                    return
                raw = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                if status == 307:
                    self.send_header("Location", "/redirect-target")
                self.end_headers()
                self.wfile.write(raw)

            do_GET = exchange
            do_POST = exchange

            def log_message(self, *_):
                pass

        with serve_http(ControlHandler) as origin:
            yield origin, requests

    return serve


PROPOSALS = {"intents": [{
    "symbol": "TSLA",
    "action": "BUY",
    "notional_usd": "100",
    "confidence": 0.8,
    "expected_return_pct": 6.0,
    "horizon": {"min_hours": 24, "max_hours": 48},
    "thesis": ["The observed close and report justify a new allocation."],
    "invalidation_conditions": ["Reassess if the new report disappoints."],
    "evidence_ids": ["TSLA:market_report", "TSLA:fundamentals_report"],
    "max_execution_cost_bps": 100,
}]}


class MockProvider(SimpleChatModel):
    observe_request: Callable

    @property
    def _llm_type(self) -> str:
        return "provider-transport-test"

    def _call(self, messages, stop=None, run_manager=None, **kwargs):
        raise AssertionError("the transport returns structured evidence")

    def _generate(self, messages, stop=None, run_manager=None, **kwargs):
        self.observe_request(json.loads(messages[1].content))
        return ChatResult(generations=[ChatGeneration(message=AIMessage(
            content="typed response fixture",
            usage_metadata={"input_tokens": 80, "output_tokens": 240, "total_tokens": 320},
        ))])

    def with_structured_output(self, schema, **kwargs):
        assert schema is IntentProposals
        return self | RunnableLambda(lambda _: IntentProposals.model_validate(PROPOSALS))


class ExitProvider(MockProvider):
    def with_structured_output(self, schema, **kwargs):
        assert schema is IntentProposals
        sale = PROPOSALS["intents"][0] | {
            "action": "SELL", "notional_usd": "110", "expected_return_pct": -5.0,
            "thesis": ["The issuer-specific update changes the forward thesis."],
            "evidence_ids": ["TSLA:news_report"],
        }
        return self | RunnableLambda(lambda _: IntentProposals.model_validate({"intents": [sale]}))
