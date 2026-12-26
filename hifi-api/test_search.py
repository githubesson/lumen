"""Exercise searches whose caller hangs up, with the pinned hifi dependency stubbed."""

import asyncio
import importlib
import sys
import types
import unittest
from unittest.mock import AsyncMock, patch

import httpx
from fastapi import FastAPI, HTTPException


hifi = types.ModuleType("main")
hifi.app = FastAPI()
hifi.TOKEN_FILE = "/nonexistent/lumen-test-token.json"
hifi._creds = []
hifi._catalog_cred = None
hifi._refresh_locks = {}
hifi.COUNTRY_CODE = "US"
hifi.make_request = AsyncMock()
hifi.authed_get_json = AsyncMock()
auth = types.ModuleType("tidal_auth")
auth.tidal_auth = types.SimpleNamespace()
with patch.dict(sys.modules, {"main": hifi, "tidal_auth": auth}):
    extension = importlib.import_module("lumen_hifi")


class SearchTests(unittest.IsolatedAsyncioTestCase):
    def get(self, path):
        client = httpx.AsyncClient(transport=httpx.ASGITransport(app=extension.app), base_url="http://test")
        self.addAsyncCleanup(client.aclose)
        return client.get(path)

    async def test_hanging_up_stops_the_upstream_request(self):
        started = asyncio.Event()
        stopped = asyncio.Event()

        async def upstream(url, *, params):
            started.set()
            try:
                await asyncio.Event().wait()
            finally:
                stopped.set()

        messages = asyncio.Queue()
        messages.put_nowait({"type": "http.request", "body": b"", "more_body": False})
        sent = []
        scope = {
            "type": "http", "asgi": {"version": "3.0"}, "http_version": "1.1", "method": "GET",
            "scheme": "http", "path": "/lumen/search/albums", "raw_path": b"/lumen/search/albums",
            "query_string": b"q=hello", "root_path": "", "headers": [],
            "client": ("test", 1), "server": ("test", 80),
        }

        async def send(message):
            sent.append(message)

        with patch.object(hifi, "make_request", upstream):
            request = asyncio.create_task(extension.app(scope, messages.get, send))
            await asyncio.wait_for(started.wait(), 1)
            self.assertFalse(stopped.is_set())
            messages.put_nowait({"type": "http.disconnect"})
            await asyncio.wait_for(request, 1)
        self.assertTrue(stopped.is_set())
        self.assertEqual(sent, [])

    async def test_answers_and_errors_still_reach_a_caller_that_waits(self):
        with patch.object(hifi, "make_request", AsyncMock(return_value={"data": {"items": []}})):
            response = await self.get("/lumen/search/albums?q=hello")
        self.assertEqual((response.status_code, response.json()), (200, {"data": {"items": []}}))
        refused = HTTPException(status_code=429, detail="Upstream API error")
        with patch.object(hifi, "make_request", AsyncMock(side_effect=refused)):
            response = await self.get("/lumen/search/albums?q=hello")
        self.assertEqual(response.status_code, 429)


if __name__ == "__main__":
    unittest.main()
