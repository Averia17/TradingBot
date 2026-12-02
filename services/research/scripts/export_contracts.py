"""Export the serialized Python research contracts."""

import json
from pathlib import Path

from tradingbot.contracts import DecisionBatch, PortfolioSnapshot

ROOT = Path(__file__).resolve().parents[3]


def export():
    target = ROOT / "contracts"
    target.mkdir(exist_ok=True)
    for name, model in (("schema", DecisionBatch), ("portfolio.schema", PortfolioSnapshot)):
        content = json.dumps(model.model_json_schema(mode="serialization"), indent=2) + "\n"
        (target / f"{name}.json").write_text(content, encoding="utf-8")


if __name__ == "__main__":
    export()
