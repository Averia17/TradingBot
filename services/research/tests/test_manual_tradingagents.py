import json
from datetime import UTC, datetime
from uuid import uuid4

import pytest

from tradingbot.adapters import tradingagents
from tradingbot.budget import CallBudget
from tradingbot.contracts import PortfolioSnapshot
from tradingbot.equity_thesis import Forecast


@pytest.mark.parametrize("structured", [False, True])
def test_real_v1_manual_runtime_reads_native_openai_stream_without_egress(
    tmp_path, monkeypatch, structured
):
    credential = "scripted-openai-model-key"
    monkeypatch.setenv("OPENAI_API_KEY", credential)
    sent = tmp_path / "requests"
    as_of = datetime(2026, 10, 4, tzinfo=UTC)
    output = {
        "expected_price_return_bps": 0,
        "uncertainty_bps": 41,
        "review_in_hours": 2,
        "thesis": "fixture",
        "invalidation_conditions": ["fixture"],
        "evidence_keys": ["market_report"],
    }
    text = json.dumps(output) if structured else "Synthetic issuer report from pinned v1 engine"
    sse = "".join(
        f"data: {json.dumps(event)}\n\n"
        for event in [
            {
                "type": "response.output_item.added",
                "output_index": 0,
                "item": {"id": "msg_fixture", "type": "message"},
            },
            {
                "type": "response.output_text.delta",
                "item_id": "msg_fixture",
                "output_index": 0,
                "delta": text,
            },
            {
                "type": "response.completed",
                "response": {
                    "usage": {
                        "input_tokens": 33,
                        "output_tokens": 17,
                        "total_tokens": 50,
                    }
                },
            },
        ]
    )
    preload = tmp_path / "no-network.mjs"
    preload.write_text(
        f"""
import assert from "node:assert/strict";
import {{ appendFileSync }} from "node:fs";
globalThis.fetch = async (input, init) => {{
    assert.equal(String(input), "https://api.openai.com/v1/responses");
    const body = JSON.parse(init.body);
    assert.equal(body.model, "gpt-5.4");
    assert.equal(body.store, false);
    assert.equal(body.text?.format?.name ?? null, {json.dumps("Forecast" if structured else None)});
    if (!body.text?.format) {{
        assert.ok(JSON.stringify(body.input).includes({json.dumps(as_of.isoformat())}));
        assert.ok(JSON.stringify(body.input).includes("875"));
    }}
    assert.equal(new Headers(init.headers).get("authorization"), {json.dumps(f"Bearer {credential}")});
    appendFileSync({json.dumps(str(sent))}, "model\\n");
    return new Response({json.dumps(sse)}, {{ headers: {{ "Content-Type": "text/event-stream" }} }});
}};
""".strip(),
        encoding="utf-8",
    )
    bridge = tradingagents.run_engine_bridge

    def offline_bridge(*args, env=None, **kwargs):
        return bridge(
            *args, env=(env or {}) | {"NODE_OPTIONS": f"--import={preload.as_uri()}"}, **kwargs
        )

    monkeypatch.setattr(tradingagents, "run_engine_bridge", offline_bridge)
    budget = CallBudget(1)
    runtime = tradingagents.create_runtime(
        {"quick_think_llm": "gpt-5.4", "deep_think_llm": "gpt-5.4"}, budget=budget
    )
    if structured:
        prompt = [{"role": "system", "content": "fixture"}, {"role": "user", "content": "evidence"}]
        assert runtime.with_structured_output(Forecast).invoke(prompt) == Forecast.model_validate(
            output
        )
    else:
        book = PortfolioSnapshot(
            snapshot_id=uuid4(), as_of=as_of, cash_usd="1000", reserved_cash_usd="125"
        )
        assert runtime.collect_reports(["TSLA"], "2026-10-04", book) == {
            "TSLA": {"market_report": text}
        }

    assert sent.read_text().splitlines() == ["model"]
    assert budget.summary()["llm_calls"] == 1
    assert budget.summary()["input_tokens"] == 33
    assert budget.summary()["output_tokens"] == 17
