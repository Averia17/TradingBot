ARG PYTHON_IMAGE=python:3.12.13-bookworm@sha256:3cd9086bdb30f7c9bc08a3fa621d9842e0d3f6f9291aeb4677e0547817c10b12
ARG PAPER_PYTHON_IMAGE=python:3.12-slim-bookworm@sha256:935c3c5b12357a7e10caa9c1e6ca5692344d97cf229832ef584be2cec9fc03df
ARG UV_IMAGE=ghcr.io/astral-sh/uv:0.11.32@sha256:df4cae8f3a96d175e2e5f992e597550000edbe78fdc2594d5cd8de1a217f504c
ARG NODE_IMAGE=node:22-bookworm-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb
ARG GO_IMAGE=golang:1.26.5-bookworm@sha256:53eeac89074db483fdf0ab3be1df32bf6e47562263d2d0d6baa7f26acb4957dd
FROM ${UV_IMAGE} AS uv
FROM ${NODE_IMAGE} AS node
FROM ${PYTHON_IMAGE} AS research-worker-engine
WORKDIR /opt/tradingbot
ENV GIT_TERMINAL_PROMPT=0
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm
COPY tradingbot/__init__.py tradingbot/upstream.py tradingbot/tradingagents_worker_runtime.py tradingbot/tradingagents_worker_lock.json ./tradingbot/
RUN --mount=type=cache,target=/root/.npm python -m tradingbot.tradingagents_worker_runtime install

FROM ${PYTHON_IMAGE} AS research-python
WORKDIR /opt/tradingbot
ENV UV_PYTHON_DOWNLOADS=never UV_LINK_MODE=copy GIT_TERMINAL_PROMPT=0
COPY --from=uv /uv /usr/local/bin/uv
COPY pyproject.toml uv.lock ./
RUN --mount=type=cache,target=/root/.cache/uv uv sync --locked --no-dev --no-install-project
COPY tradingbot ./tradingbot
RUN --mount=type=cache,target=/root/.cache/uv uv sync --locked --no-dev

FROM ${GO_IMAGE} AS sec-capture-build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY --from=trading-api-src cmd/research-sec-capture/ ./
RUN go build -trimpath -o /research-sec-capture ./*.go

FROM ${PYTHON_IMAGE} AS market-publisher
WORKDIR /opt/tradingbot
ENV PATH=/opt/tradingbot/.venv/bin:$PATH HOME=/tmp PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1
COPY --from=research-python /opt/tradingbot /opt/tradingbot
COPY --from=sec-capture-build /research-sec-capture /usr/local/bin/research-sec-capture
USER 65532:65532
ENTRYPOINT ["python", "-m", "tradingbot.market_publication_schedule"]

FROM research-python AS research-build
COPY --from=research-worker-engine /usr/local/bin/node /usr/local/bin/node
COPY --from=research-worker-engine /opt/tradingbot/vendor/ ./vendor/
RUN <<'SH'
set -eu
.venv/bin/python - <<'PY' > release-manifest.json
import hashlib
import json
from importlib.metadata import version
from pathlib import Path

from tradingbot.tradingagents_worker_runtime import ADAPTER_CONTRACT, verify_worker_runtime

upstream = verify_worker_runtime()
print(json.dumps({
    "component": "research",
    "worker_version": version("self-custody-ai-trader"),
    "upstream_version": upstream.version,
    "upstream_sha": upstream.commit,
    "lock_sha256": hashlib.sha256(Path("uv.lock").read_bytes()).hexdigest(),
    "package_lock_sha256": upstream.package_lock_sha256,
    "compiled_dist_sha256": upstream.compiled_dist_sha256,
    "node_version": upstream.node_version,
    "adapter_contract": ADAPTER_CONTRACT,
    "research_job_schema_version": "0.3",
    "research_job_schema_versions": ["0.3"],
    "research_result_schema_version": "0.4",
    "research_result_schema_versions": ["0.4"],
    "research_job_call_budget": True,
}, sort_keys=True))
PY
SH

FROM ${PYTHON_IMAGE} AS research-runtime
WORKDIR /opt/tradingbot
ENV PATH=/opt/tradingbot/.venv/bin:$PATH HOME=/tmp PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1 GIT_OPTIONAL_LOCKS=0 GIT_TERMINAL_PROMPT=0
COPY --from=research-build /opt/tradingbot /opt/tradingbot
COPY --from=node /usr/local/bin/node /usr/local/bin/node
RUN for checkout in /opt/tradingbot/vendor/trading-agents-worker-*; do git config --system --add safe.directory "$checkout"; done \
    && install -d -o 65532 -g 65532 -m 0700 /opt/provider-home/.tradingagents
USER 65532:65532
ENTRYPOINT ["tradingbot"]
CMD ["worker"]

FROM ${PAPER_PYTHON_IMAGE} AS paper-build
WORKDIR /opt/tradingbot
ENV UV_PYTHON_DOWNLOADS=never UV_LINK_MODE=copy
COPY --from=uv /uv /usr/local/bin/uv
COPY pyproject.toml uv.lock ./
RUN --mount=type=cache,target=/root/.cache/uv uv sync --frozen --only-group paper

FROM ${PAPER_PYTHON_IMAGE} AS paper-entry
WORKDIR /opt/tradingbot
ENV PATH=/opt/tradingbot/.venv/bin:$PATH PYTHONPATH=/opt/tradingbot \
    HOME=/tmp PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1
RUN install -d -o 65532 -g 65532 -m 0700 /journal
COPY --from=trading-api-image /usr/local/bin/paper /usr/local/bin/paper
COPY --from=paper-build /opt/tradingbot/.venv ./.venv
COPY tradingbot ./tradingbot
USER 65532:65532
ENTRYPOINT ["python", "-m", "tradingbot.entry_cycles"]
CMD ["--help"]

FROM research-runtime AS research
