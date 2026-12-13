ARG EVALUATION_PYTHON_IMAGE=python:3.12-slim-bookworm@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64
ARG EVALUATION_UV_IMAGE=ghcr.io/astral-sh/uv:0.13.15@sha256:9e1afff0fa28872489c48436636abdb8b81f1a7cb4ad2052e73cb28b834f0027
FROM ${EVALUATION_UV_IMAGE} AS uv

FROM ${EVALUATION_PYTHON_IMAGE} AS build
WORKDIR /opt/evaluation
ENV UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=never
COPY --from=uv /uv /usr/local/bin/uv
COPY pyproject.toml uv.lock ./
RUN --mount=type=cache,target=/root/.cache/uv \
    uv sync --locked --no-dev --no-install-project --no-build-package nautilus-trader
COPY tradingbot_evaluation ./tradingbot_evaluation
# Build the application wheel from the copied source each time this layer runs.
RUN uv sync --locked --no-dev --no-editable --no-build-package nautilus-trader --no-cache

FROM ${EVALUATION_PYTHON_IMAGE}
WORKDIR /opt/evaluation
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
COPY --from=build /opt/evaluation/.venv ./.venv
COPY --from=build /opt/evaluation/uv.lock ./uv.lock
USER 65532:65532
ENTRYPOINT ["/opt/evaluation/.venv/bin/tradingbot-evaluation"]
CMD ["doctor"]
