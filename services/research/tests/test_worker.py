import json

import pytest
from service import SERVICE, cli

CAPABILITIES = {
    "research_call_usage": True,
    "research_job_schema_versions": ["0.3"],
    "research_result_schema_versions": ["0.4"],
}
TOKEN = "a" * 64
pytestmark = pytest.mark.usefixtures("provider_startup_available")


def worker_command(tmp_path, origin, **credentials):
    archive = SERVICE / "examples/selection"
    selection = json.loads((archive / "identity-request.json").read_bytes())
    registry = selection["identity_registry"]
    config = tmp_path / "provider.json"
    config.write_text(json.dumps({
        "llm_provider": "openai", "deep_think_llm": "gpt-fixture",
    }), encoding="utf-8")
    return cli(
        tmp_path, "worker", "--control-url", origin, "--worker-id", "integration-worker",
        "--archive-root", archive, "--identity-registry-ref", registry["ref"],
        "--identity-registry-sha256", registry["sha256"],
        "--provider-config", config, "--poll-interval", "0.001",
        **(credentials or {"TRADINGBOT_RESEARCH_WORKER_TOKEN": TOKEN}),
    )


@pytest.mark.parametrize(
    "change",
    [{"research_call_usage": False}, {"research_job_schema_versions": ["0.2"]},
     {"research_result_schema_versions": ["0.3"]}],
    ids=["missing_usage", "invalid_job_version", "invalid_result_version"],
)
def test_worker_invalid_capabilities(tmp_path, control_server, change):
    with control_server(lambda *_: (200, CAPABILITIES | change)) as (origin, requests):
        result = worker_command(tmp_path, origin)
    assert result.returncode == 2
    assert [(method, path) for method, path, *_ in requests] == [("GET", "/v1/capabilities")]
    assert "Authorization" not in requests[0][2]


def test_worker_claim_replay_success(tmp_path, control_server):
    attempts = []

    def respond(method, path, headers, body):
        if method == "GET" and path == "/v1/capabilities":
            return 200, CAPABILITIES
        if method == "POST" and path == "/v1/research/jobs/claim":
            attempts.append(body)
            return (503 if len(attempts) == 1 else 422), {}
        return 404, {}

    with control_server(respond) as (origin, _):
        result = worker_command(tmp_path, origin)

    assert result.returncode == 2
    assert len(attempts) == 2 and attempts[0] == attempts[1]


def test_worker_claim_redirect_err(tmp_path, control_server):
    def respond(method, path, headers, body):
        if method == "GET" and path == "/v1/capabilities":
            return 200, CAPABILITIES
        return 307, {}

    with control_server(respond) as (origin, requests):
        result = worker_command(tmp_path, origin)

    assert result.returncode == 2
    assert [path for _, path, *_ in requests] == ["/v1/capabilities", "/v1/research/jobs/claim"]
    assert requests[1][2]["Authorization"] == f"Bearer {TOKEN}"


def test_worker_claim_reads_token_file(tmp_path, control_server):
    token_file = tmp_path / "worker-token"
    token_file.write_bytes(TOKEN.encode() + b"\r\n")

    def respond(method, path, headers, body):
        if method == "GET" and path == "/v1/capabilities":
            return 200, CAPABILITIES
        return 422, {}

    with control_server(respond) as (origin, requests):
        result = worker_command(tmp_path, origin, TRADINGBOT_RESEARCH_WORKER_TOKEN_FILE=str(token_file))
    assert result.returncode == 2
    assert requests[1][2]["Authorization"] == f"Bearer {TOKEN}"
    assert TOKEN.encode() not in result.stderr


def test_worker_rejects_conflicting_token_sources(tmp_path, control_server):
    token_file = tmp_path / "worker-token"
    token_file.write_text(TOKEN, encoding="ascii")
    with control_server(lambda *_: (404, {})) as (origin, requests):
        result = worker_command(
            tmp_path, origin, TRADINGBOT_RESEARCH_WORKER_TOKEN=TOKEN,
            TRADINGBOT_RESEARCH_WORKER_TOKEN_FILE=str(token_file),
        )
    assert result.returncode == 2
    assert requests == []
    assert TOKEN.encode() not in result.stderr


@pytest.mark.parametrize(
    "origin",
    ["http://user:fixture@localhost", "http://localhost/#fragment", "ftp://localhost", "http://localhost/jobs"],
    ids=["credentials", "fragment", "invalid_scheme", "invalid_path"],
)
def test_worker_invalid_control_origin(tmp_path, origin):
    result = worker_command(tmp_path, origin)
    assert result.returncode == 2
    assert origin not in result.stderr.decode()


def test_worker_missing_owner_pins(tmp_path, control_server):
    with control_server(lambda *_: (404, {})) as (origin, requests):
        result = cli(tmp_path, "worker", "--control-url", origin)
    assert result.returncode == 2
    assert requests == []
