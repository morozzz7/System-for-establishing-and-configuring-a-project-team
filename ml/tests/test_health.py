"""Smoke tests for ML service health and stub endpoints."""

from __future__ import annotations

import asyncio

import pytest
import pytest_asyncio
from app.extract import router as extract_router
from app.llm.config import LLMSettings
from app.main import app
from httpx import ASGITransport, AsyncClient


@pytest_asyncio.fixture()
async def client():
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as c:
        yield c


@pytest.mark.asyncio
async def test_healthz(client: AsyncClient) -> None:
    resp = await client.get("/healthz")
    assert resp.status_code == 200
    body = resp.json()
    assert body["status"] == "ok"
    assert body["service"] == "ml-service"
    assert body["version"] == "1.0.0"
    assert isinstance(body["uptime_s"], int)


@pytest.mark.asyncio
async def test_readyz(client: AsyncClient) -> None:
    resp = await client.get("/readyz")
    assert resp.status_code == 200
    body = resp.json()
    assert body["ready"] is True
    assert "extract" in body["capabilities"]
    assert "solver" in body
    assert "limits" in body


@pytest.mark.asyncio
async def test_readyz_optimize_capability_and_solver_version(
    client: AsyncClient,
) -> None:
    resp = await client.get("/readyz")
    body = resp.json()
    assert body["capabilities"]["optimize"] == "ready"
    assert body["solver"]["name"] == "ortools-cp-sat"
    assert body["solver"]["version"].count(".") >= 2


@pytest.mark.asyncio
async def test_extract_invalid_body_422(client: AsyncClient) -> None:
    """Real /v1/extract returns 422 on invalid request body (was 501 stub)."""
    resp = await client.post("/v1/extract", json={})
    assert resp.status_code == 422
    body = resp.json()
    assert body["status"] == 422
    assert body["code"] == "INVALID_REQUEST"
    assert "request_id" in body
    assert isinstance(body["reason_codes"], list)


@pytest.mark.asyncio
async def test_extract_cancels_processing_when_budget_expires(
    client: AsyncClient, monkeypatch: pytest.MonkeyPatch
) -> None:
    stopped = asyncio.Event()

    async def waiting_for_provider(*args, **kwargs):
        try:
            await asyncio.sleep(10)
        finally:
            stopped.set()

    monkeypatch.setattr(extract_router, "llm_extract", waiting_for_provider)
    monkeypatch.setattr(
        extract_router,
        "get_settings",
        lambda: LLMSettings(api_key="test-key", timeout_ms=20),
    )
    resp = await client.post(
        "/v1/extract",
        json={
            "request_id": "req_test00000001",
            "brief_id": "brf_test0001",
            "locale": "ru",
            "brief": {
                "text": "Разработать сервис на Go",
                "source_type": "pdf",
                "language": "ru",
            },
            "taxonomy": {},
            "options": {"timeout_ms": 1000},
        },
    )
    assert resp.status_code == 408
    assert resp.json()["reason_codes"] == ["ML_TIMEOUT"]
    assert stopped.is_set()


@pytest.mark.asyncio
async def test_embed_validation_error(client: AsyncClient) -> None:
    resp = await client.post("/v1/embed", json={})
    assert resp.status_code == 422
    body = resp.json()
    assert body["code"] == "VALIDATION_FAILED"


@pytest.mark.asyncio
async def test_optimize_invalid_body_422(client: AsyncClient) -> None:
    """Real /v1/optimize returns 422 on an empty request body (was 501 stub)."""
    resp = await client.post("/v1/optimize", json={})
    assert resp.status_code == 422
    body = resp.json()
    assert body["status"] == 422
    assert body["code"] == "INVALID_REQUEST"
    assert "request_id" in body
    assert isinstance(body["reason_codes"], list)


@pytest.mark.asyncio
async def test_embed_validation_respects_request_id_header(client: AsyncClient) -> None:
    """Embed validation errors echo X-Request-Id in the Problem response."""
    resp = await client.post(
        "/v1/embed",
        json={},
        headers={"X-Request-Id": "req_test00000001"},
    )
    assert resp.status_code == 422
    body = resp.json()
    assert body["request_id"] == "req_test00000001"
