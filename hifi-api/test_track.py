"""Exercise the track details route with the pinned hifi dependency stubbed."""

import asyncio
import gc
import unittest
from unittest.mock import AsyncMock

import httpx
from fastapi import HTTPException

from hifi_fixture import load_extension

TRACK_URL = "https://api.tidal.com/v1/tracks/123"
CREDITS_URL = TRACK_URL + "/credits"
ALBUM_URL = "https://api.tidal.com/v1/albums/77"

hifi, extension = load_extension()


class TrackTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        hifi.get_catalog_token_for_cred = AsyncMock(return_value=("token", {"test": True}))
        self.calls = []
        self.responses = {
            TRACK_URL: {"id": 123, "title": "Song", "copyright": "(P) 2023 Label", "album": {"id": 77, "title": "Album"}},
            CREDITS_URL: [
                {"type": "Producer", "contributors": [{"id": 1, "name": " Maker "}, {"name": "Other"}]},
                {"type": "Composer", "contributors": []},
            ],
            ALBUM_URL: {"id": 77, "title": "Album", "releaseDate": "2023-03-17"},
        }

        async def upstream(url, *, params, token, cred):
            self.assertEqual(token, "token")
            self.assertEqual(cred, {"test": True})
            self.assertEqual(params, {"countryCode": "US"})
            self.calls.append(url)
            result = self.responses[url]
            if isinstance(result, BaseException):
                raise result
            return result, token, cred

        hifi.authed_get_json = AsyncMock(side_effect=upstream)
        self.client = httpx.AsyncClient(
            transport=httpx.ASGITransport(app=extension.app), base_url="http://test"
        )

    async def asyncTearDown(self):
        await self.client.aclose()

    async def test_combines_track_album_and_credits(self):
        response = await self.client.get("/lumen/track?id=123")
        self.assertEqual(response.status_code, 200)
        self.assertEqual(
            response.json(),
            {
                "track": self.responses[TRACK_URL],
                "album": {"releaseDate": "2023-03-17"},
                # Names are trimmed and roles without anyone are dropped; a
                # contributor who is a TIDAL artist keeps their artist id.
                "credits": [
                    {
                        "type": "Producer",
                        "names": ["Maker", "Other"],
                        "contributors": [{"name": "Maker", "id": "1"}, {"name": "Other"}],
                    }
                ],
                "failed_sections": [],
                "refused_sections": {},
            },
        )
        self.assertEqual(sorted(self.calls), sorted([TRACK_URL, CREDITS_URL, ALBUM_URL]))

    async def test_failed_sections_keep_the_track(self):
        for broken in ("album", "credits", "both"):
            with self.subTest(broken=broken):
                responses = self.responses.copy()
                if broken in ("album", "both"):
                    self.responses[ALBUM_URL] = RuntimeError("upstream secret must not leak")
                if broken in ("credits", "both"):
                    self.responses[CREDITS_URL] = RuntimeError("upstream secret must not leak")
                response = await self.client.get("/lumen/track?id=123")
                self.responses = responses
                self.assertEqual(response.status_code, 200)
                self.assertNotIn("upstream secret", response.text)
                data = response.json()
                self.assertEqual(data["track"]["title"], "Song")
                want = ["album", "credits"] if broken == "both" else [broken]
                self.assertEqual(data["failed_sections"], want)
                self.assertEqual(data["album"] is None, broken in ("album", "both"))
                self.assertEqual(data["credits"] == [], broken in ("credits", "both"))

    async def test_malformed_sections_are_failures(self):
        malformed = {
            CREDITS_URL: (
                {},
                [None],
                [{"type": "Producer"}],
                [{"type": 5, "contributors": []}],
                [{"type": "Producer", "contributors": [{"name": None}]}],
            ),
            ALBUM_URL: (None, [], {"releaseDate": 2023}),
        }
        for url, payloads in malformed.items():
            section = "credits" if url == CREDITS_URL else "album"
            for payload in payloads:
                with self.subTest(section=section, payload=payload):
                    original = self.responses[url]
                    self.responses[url] = payload
                    response = await self.client.get("/lumen/track?id=123")
                    self.responses[url] = original
                    self.assertEqual(response.status_code, 200)
                    self.assertEqual(response.json()["failed_sections"], [section])

    async def test_contributor_ids_are_kept_only_when_tidal_could_have_issued_them(self):
        self.responses[CREDITS_URL] = [
            {
                "type": "Producer",
                "contributors": [
                    {"id": 24419001, "name": "Number"},
                    {"id": "18839152", "name": "Text"},
                    {"id": 0, "name": "Zero"},
                    {"id": -4, "name": "Negative"},
                    {"id": True, "name": "Flag"},
                    {"id": "12a", "name": "Letters"},
                    {"id": "000", "name": "Zeros"},
                    {"id": "١٢", "name": "Arabic digits"},
                    {"id": None, "name": "Null"},
                    {"id": 7, "name": "  "},
                    {"name": "Missing"},
                ],
            }
        ]
        response = await self.client.get("/lumen/track?id=123")
        self.assertEqual(response.status_code, 200)
        data = response.json()
        # A bad id is only a name without a link, never a failed section.
        self.assertEqual(data["failed_sections"], [])
        [credit] = data["credits"]
        self.assertEqual(
            credit["contributors"],
            [
                {"name": "Number", "id": "24419001"},
                {"name": "Text", "id": "18839152"},
                {"name": "Zero"},
                {"name": "Negative"},
                {"name": "Flag"},
                {"name": "Letters"},
                {"name": "Zeros"},
                {"name": "Arabic digits"},
                {"name": "Null"},
                {"name": "Missing"},
            ],
        )
        self.assertEqual(credit["names"], [c["name"] for c in credit["contributors"]])

    async def test_empty_credits_are_not_a_failure(self):
        self.responses[CREDITS_URL] = []
        response = await self.client.get("/lumen/track?id=123")
        self.assertEqual(response.json()["credits"], [])
        self.assertEqual(response.json()["failed_sections"], [])

    async def test_track_without_album_skips_the_album_lookup(self):
        for album in (None, {}, {"id": None}, {"id": True}, {"id": "../x"}):
            with self.subTest(album=album):
                self.calls.clear()
                self.responses[TRACK_URL] = {"id": 123, "title": "Song", "album": album}
                response = await self.client.get("/lumen/track?id=123")
                self.assertEqual(response.status_code, 200)
                self.assertIsNone(response.json()["album"])
                self.assertEqual(response.json()["failed_sections"], [])
                self.assertNotIn(ALBUM_URL, self.calls)

    async def test_missing_or_malformed_track_is_gateway_error(self):
        for broken in (RuntimeError("upstream secret must not leak"), None, [], {"id": 123}, {"title": "Song"}):
            with self.subTest(broken=broken):
                self.responses[TRACK_URL] = broken
                response = await self.client.get("/lumen/track?id=123")
                self.assertEqual(response.status_code, 502)
                self.assertEqual(response.json(), {"detail": "TIDAL track unavailable"})

    async def test_refused_section_keeps_tidals_reason(self):
        self.responses[CREDITS_URL] = HTTPException(status_code=403, detail="Not available in your region")
        self.responses[ALBUM_URL] = RuntimeError("failed")
        response = await self.client.get("/lumen/track?id=123")
        self.assertEqual(response.status_code, 200)
        data = response.json()
        self.assertEqual(sorted(data["failed_sections"]), ["album", "credits"])
        self.assertEqual(data["refused_sections"], {"credits": "Not available in your region"})

    async def test_refused_track_keeps_tidals_reason(self):
        self.responses[TRACK_URL] = HTTPException(status_code=403, detail="Not available in your region")
        response = await self.client.get("/lumen/track?id=123")
        self.assertEqual(response.status_code, 403)
        self.assertEqual(response.json(), {"detail": "Not available in your region"})

    async def test_credits_failure_before_a_track_failure_is_not_left_unread(self):
        credits_failed = asyncio.Event()

        async def fail(url, **kwargs):
            if url == CREDITS_URL:
                credits_failed.set()
                raise RuntimeError("credits failed")
            await asyncio.wait_for(credits_failed.wait(), timeout=1)
            raise RuntimeError("track failed")

        hifi.authed_get_json.side_effect = fail
        loop = asyncio.get_running_loop()
        self.addCleanup(loop.set_exception_handler, loop.get_exception_handler())
        errors = []
        loop.set_exception_handler(lambda _, context: errors.append(context["message"]))

        response = await self.client.get("/lumen/track?id=123")
        self.assertEqual(response.status_code, 502)
        self.assertTrue(credits_failed.is_set())
        # asyncio reports an unobserved exception when the task is collected.
        gc.collect()
        self.assertEqual(errors, [])

    async def test_token_failure_is_gateway_error(self):
        hifi.get_catalog_token_for_cred.side_effect = RuntimeError("private auth error")
        response = await self.client.get("/lumen/track?id=123")
        self.assertEqual(response.status_code, 502)
        self.assertEqual(response.json(), {"detail": "TIDAL track unavailable"})
        hifi.authed_get_json.assert_not_awaited()

    async def test_invalid_id_does_not_call_upstream(self):
        response = await self.client.get("/lumen/track?id=0")
        self.assertEqual(response.status_code, 400)
        hifi.get_catalog_token_for_cred.assert_not_awaited()

    async def test_cancellation_is_not_a_failed_section(self):
        self.responses[CREDITS_URL] = asyncio.CancelledError()
        with self.assertRaises(asyncio.CancelledError):
            await self.client.get("/lumen/track?id=123")


if __name__ == "__main__":
    unittest.main()
