"""Run with: python -m unittest discover deployments/camoufox (needs fastapi; the browser itself is stubbed)."""

import asyncio
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

stub = types.ModuleType("camoufox.async_api")
stub.AsyncCamoufox = object
sys.modules.setdefault("camoufox", types.ModuleType("camoufox"))
sys.modules.setdefault("camoufox.async_api", stub)

import app  # noqa: E402


class FakePage:
    url = "https://www.instagram.com/"

    def on(self, *_):
        pass

    def is_closed(self):
        return False

    async def goto(self, *_, **__):
        pass

    async def evaluate(self, *_):
        return 1


class FakeContext:
    def __init__(self):
        self.jar = []

    async def new_page(self):
        return FakePage()

    async def cookies(self):
        return self.jar

    async def clear_cookies(self):
        self.jar = []

    async def add_cookies(self, cookies):
        self.jar += cookies


class FakeRequest:
    def __init__(self, raw):
        self.raw = raw

    async def body(self):
        return self.raw.encode()


class FakeResponse:
    url = "https://www.instagram.com/"
    status = 200
    headers = {"content-type": "text/html"}  # Playwright hides cookie headers here

    async def header_values(self, name):
        return ["rur=x; Path=/", 'sessionid=""; Max-Age=0'] if name == "set-cookie" else []


EXPORT = ".instagram.com\tTRUE\t/\tTRUE\t2147483647\tsessionid\tfake\n"


class SidecarTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.context = FakeContext()
        self.launched = {}
        test = self

        class FakeCamoufox:
            def __init__(self, **opts):
                test.launched = opts

            async def __aenter__(self):
                return test.context

            async def __aexit__(self, *_):
                pass

        for name, value in {
            "AsyncCamoufox": FakeCamoufox,
            "PROFILE_DIR": self.dir.name + "/profile",
            "REJECTED_MARK": Path(self.dir.name) / "session_rejected",
        }.items():
            patch = mock.patch.object(app, name, value)
            patch.start()
            self.addCleanup(patch.stop)
        app.state.update(manager=None, context=None, page=None, lock=asyncio.Lock())

    def test_firefox_never_deletes_cookies_by_itself(self):
        asyncio.run(app.launch_browser())
        prefs = self.launched["firefox_user_prefs"]
        self.assertIs(prefs["privacy.purge_trackers.enabled"], False)
        self.assertEqual(prefs["privacy.bounceTrackingProtection.mode"], 0)
        self.assertIs(prefs["privacy.sanitize.sanitizeOnShutdown"], False)

    def test_lost_cookies_are_not_a_rejection(self):
        async def run():
            await app.session_import(FakeRequest(EXPORT))
            seen = [(await app.status())["session"]]
            self.context.jar = []
            seen.append((await app.status())["session"])
            await app.capture_response(FakeResponse())
            seen.append((await app.status())["session"])
            await app.session_import(FakeRequest(EXPORT))
            self.context.jar = []
            seen.append((await app.status())["session"])
            return seen

        self.assertEqual(asyncio.run(run()), ["ok", "lost", "rejected", "lost"])

    def test_session_verdict(self):
        for header, want in {
            "": None,
            'csrftoken=""; Max-Age=0; Path=/': None,
            "sessionid=abc; Expires=Fri, 01 Jan 2027 00:00:00 GMT; Max-Age=31536000": "set",
            'sessionid=""; Domain=.instagram.com; Max-Age=0': "rejected",
            "sessionid=abc; expires=Thu, 01 Jan 1970 00:00:00 GMT": "rejected",
            'rur=""; Max-Age=0\nsessionid=abc; Max-Age=100': "set",
            'mid=x; Expires=Fri, 01 Jan 2027 00:00:00 GMT, sessionid=""; Max-Age=0': "rejected",
            'ig_sessionid=""; Max-Age=0': None,
        }.items():
            with self.subTest(header=header):
                self.assertEqual(app.session_verdict(header), want)


if __name__ == "__main__":
    unittest.main()
