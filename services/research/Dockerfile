ARG PYTHON_IMAGE=python:3.12.16-bookworm@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7
ARG PAPER_PYTHON_IMAGE=python:3.12-slim-bookworm@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64
ARG UV_IMAGE=ghcr.io/astral-sh/uv:0.13.15@sha256:9e1afff0fa28872489c48436636abdb8b81f1a7cb4ad2052e73cb28b834f0027
ARG NODE_IMAGE=node:22-bookworm-slim@sha256:bb1bfa8eeb0ecbb463fc52f1b689d147b73f53cc57ab6cf0d22eb27504e27070
ARG GO_IMAGE=golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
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
    "research_job_call_budget": False,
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
