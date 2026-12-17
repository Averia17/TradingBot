"""Local milestone tests must never spend API credits or query market providers."""

import socket

import pytest

pytest_plugins = ("mocks",)


@pytest.fixture
def provider_startup_available(monkeypatch):
    from tradingbot import worker
    from tradingbot.adapters import prepared_provider

    monkeypatch.setattr(prepared_provider, "provider_readiness", lambda _: {"provider": "ok"})
    monkeypatch.setattr(worker, "https_read_status", lambda *_: "http_401")


@pytest.fixture(autouse=True)
def no_network(monkeypatch):
    def refuse(*args, **kwargs):
        raise OSError("external network is disabled in local research tests")

    connect = socket.socket.connect
    connect_ex = socket.socket.connect_ex
    getaddrinfo = socket.getaddrinfo

    def local_only(invoke):
        def guarded(host_or_socket, port_or_address, *args, **kwargs):
            host = (
                port_or_address[0] if isinstance(port_or_address, tuple) else None
            ) if isinstance(host_or_socket, socket.socket) else host_or_socket
            if host not in {"127.0.0.1", "::1"}:
                refuse()
            return invoke(host_or_socket, port_or_address, *args, **kwargs)
        return guarded

    monkeypatch.setattr(socket.socket, "connect", local_only(connect))
    monkeypatch.setattr(socket.socket, "connect_ex", local_only(connect_ex))
    monkeypatch.setattr(socket, "getaddrinfo", local_only(getaddrinfo))
    # yfinance uses native libcurl instead of Python's socket layer.
    from curl_cffi import requests

    monkeypatch.setattr(requests.Session, "request", refuse)
    monkeypatch.setattr(requests.AsyncSession, "request", refuse)
