"""Thin HTTP wrapper around a persistent Camoufox profile.

Endpoints:
  POST /fetch            run fetch() inside an instagram.com page context
  POST /session/import   replace cookies from a Netscape cookie file
  POST /session/clear    wipe the browser profile, cookies included
  GET  /session/status   cookie health, last error, captured request identity
  GET  /healthz          container health check, never waits for the browser

One browser, one persistent profile on /data/profile. No CDP port.
Request identity (x-asbd-id, graphql doc_id, fb_dtsg, www-claim) is captured
at runtime from the browser network events of instagram's own requests,
never hardcoded.
"""

import asyncio
import json
import os
import re
import shutil
import time
from contextlib import asynccontextmanager
from pathlib import Path
from urllib.parse import parse_qsl, quote_plus, urlencode, urlparse

from camoufox.async_api import AsyncCamoufox
from fastapi import FastAPI, HTTPException, Request
from pydantic import BaseModel

PROFILE_DIR = "/data/profile"
PAGE_TIMEOUT_MS = 45000
HARVEST_TIMEOUT_S = 8
CLOSE_TIMEOUT_S = 20
REJECTED_MARK = Path("/data/session_rejected")
FIREFOX_PREFS = {
    "permissions.default.image": 2,
    "media.autoplay.default": 5,
    "media.autoplay.blocking_policy": 2,
    "image.animation_mode": "none",
    "layout.frame_rate": 1,
    "dom.min_background_timeout_value": 10000,
    "browser.sessionhistory.max_entries": 2,
    "browser.sessionhistory.max_total_viewers": 0,
    # instagram.com is on the tracker list and nobody clicks in this browser, so the daily cleanups delete its cookies
    "privacy.purge_trackers.enabled": False,
    "privacy.bounceTrackingProtection.mode": 0,
    "privacy.sanitize.sanitizeOnShutdown": False,
}
# firefox silently drops cookies that expire more than 400 days ahead
MAX_COOKIE_AGE_S = 399 * 24 * 3600

state = {
    "manager": None,
    "context": None,
    "page": None,
    "lock": asyncio.Lock(),
    "last_error": None,
    "ready": False,
    "asbd_id": None,
    "doc_id": None,
    "www_claim": None,
    "fb_dtsg": None,
    "relay_vars": {},
    "capture_error": None,
}

_REQUEST_SPECIFIC_VARS = frozenset({"username", "after", "before", "first", "last", "data"})


@asynccontextmanager
async def lifespan(_app: FastAPI):
    await launch_browser()
    yield
    await close_browser()


app = FastAPI(lifespan=lifespan)


class FetchReq(BaseModel):
    url: str
    method: str = "GET"
    body: str | None = None
    navigate: str | None = None


def parse_netscape(raw: str) -> list[dict]:
    cookies = []
    for line in raw.splitlines():
        http_only = line.startswith("#HttpOnly_")
        if http_only:
            line = line[len("#HttpOnly_"):]
        elif line.startswith("#") or not line.strip():
            continue
        parts = line.split("\t")
        if len(parts) < 7 or not is_instagram_host(parts[0].removeprefix(".")):
            continue
        try:
            expires = int(float(parts[4]))
        except (ValueError, OverflowError):
            # the message must not quote the cookie line
            raise ValueError("an instagram.com cookie has a bad expiry") from None
        cookies.append({
            "name": parts[5],
            "value": "".join(parts[6:]),
            "domain": parts[0],
            "path": parts[2],
            "secure": parts[3] == "TRUE",
            "httpOnly": http_only,
            # 0 marks a session cookie in the file, playwright wants -1
            "expires": min(expires, int(time.time()) + MAX_COOKIE_AGE_S) if expires > 0 else -1,
        })
    if not cookies:
        raise ValueError("no instagram.com cookies in the file")
    return cookies


def is_instagram_host(host: str) -> bool:
    host = host.lower()
    return host == "instagram.com" or host.endswith(".instagram.com")


def is_instagram(url: str) -> bool:
    return is_instagram_host(urlparse(url).hostname or "")


def clear_identity() -> None:
    state.update(doc_id=None, fb_dtsg=None, relay_vars={}, www_claim=None, capture_error=None)


async def capture_request(req) -> None:
    """Page-network level capture: instagram's own code does not always go
    through the wrapped window.fetch, so record the profile-posts graphql
    request straight from the browser network events."""
    try:
        if "/api/graphql" not in req.url and "/graphql/query" not in req.url:
            return
        post = req.post_data
        if isinstance(post, bytes):
            post = post.decode("utf-8", "replace")
        if not post or "PolarisProfilePostsQuery" not in post or "__dyn=" not in post:
            return
        hdrs = req.headers
        parsed = dict(parse_qsl(post))
        if parsed.get("doc_id"):
            state["doc_id"] = parsed["doc_id"]
        if parsed.get("fb_dtsg"):
            state["fb_dtsg"] = parsed["fb_dtsg"]
        if parsed.get("variables"):
            try:
                rv = json.loads(parsed["variables"])
                if isinstance(rv, dict):
                    state["relay_vars"] = {k: v for k, v in rv.items() if k not in _REQUEST_SPECIFIC_VARS}
            except ValueError:
                pass
        if hdrs.get("x-asbd-id") or hdrs.get("X-ASBD-ID"):
            state["asbd_id"] = hdrs.get("x-asbd-id") or hdrs.get("X-ASBD-ID")
    except Exception as e:  # noqa: BLE001 - capture must never break the request flow
        state["capture_error"] = str(e)


def merge_relay_vars(body: str, relay_vars: dict) -> str:
    """Merge captured relay provider variables into a form-encoded GraphQL body."""
    if not relay_vars or "variables=" not in body:
        return body
    pairs = parse_qsl(body, keep_blank_values=True)
    out = []
    changed = False
    for k, v in pairs:
        if k == "variables":
            try:
                data = json.loads(v)
                if isinstance(data, dict):
                    v = json.dumps({**data, **relay_vars}, separators=(",", ":"))
                    changed = True
            except ValueError:
                pass
        out.append((k, v))
    return urlencode(out) if changed else body


def session_verdict(set_cookie: str) -> str | None:
    """Tell what a Set-Cookie header does to the login: "set", "rejected", or None when it leaves sessionid alone."""
    verdict = None
    for cookie in re.split(r"[\r\n]+|,\s*(?=[\w-]+=)", set_cookie):
        name, _, rest = cookie.strip().partition("=")
        if name != "sessionid":
            continue
        value, _, attrs = rest.partition(";")
        attrs = attrs.lower()
        dead = not value.strip(' "') or re.search(r"max-age=(0|-\d+)\b", attrs) or re.search(r"expires=[^;]*\b1970\b", attrs)
        verdict = "rejected" if dead else "set"
    return verdict


def remember_verdict(verdict: str) -> None:
    if verdict == "rejected":
        REJECTED_MARK.touch()
    else:
        REJECTED_MARK.unlink(missing_ok=True)


async def capture_response(resp) -> None:
    try:
        # resp.headers leaves out cookie headers
        verdict = session_verdict("\n".join(await resp.header_values("set-cookie"))) if is_instagram(resp.url) else None
        if verdict:
            print(f"ig session cookie {verdict} status={resp.status}", flush=True)
            remember_verdict(verdict)
        if "/api/graphql" not in resp.url and "/graphql/query" not in resp.url:
            return
        claim = resp.headers.get("x-ig-set-www-claim")
        if claim:
            state["www_claim"] = claim
    except Exception:  # noqa: BLE001
        pass


async def harvest() -> None:
    """Wait until instagram's own page JS fires the profile-posts graphql
    request, then take the request identity from it."""
    deadline = time.time() + HARVEST_TIMEOUT_S
    while time.time() < deadline:
        if state["doc_id"] and state["fb_dtsg"]:
            return
        await asyncio.sleep(0.5)


async def navigate(url: str) -> None:
    await state["page"].goto(url, wait_until="domcontentloaded", timeout=PAGE_TIMEOUT_MS)


async def refresh_identity(url: str) -> None:
    """Load a page and capture a new request identity from it. The old one comes
    back only if the page did not send the request that carries it."""
    old = {k: state[k] for k in ("doc_id", "fb_dtsg", "relay_vars", "www_claim")}
    clear_identity()
    try:
        await navigate(url)
        await harvest()
    finally:
        if not (state["doc_id"] and state["fb_dtsg"]):
            state.update(doc_id=old["doc_id"], fb_dtsg=old["fb_dtsg"], relay_vars=old["relay_vars"])
        if not state["www_claim"]:
            state["www_claim"] = old["www_claim"]


# UA must equal the one the instagram sessionid was minted with, else instagram returns "useragent mismatch"
IG_USER_AGENT = os.environ.get("IG_USER_AGENT", "").strip()


async def launch_browser() -> None:
    Path(PROFILE_DIR).mkdir(parents=True, exist_ok=True)
    # idle CPU savings: sidecar only harvests graphql identity via page JS,
    # images/videos/animations and 60fps WebRender are pure waste without a GPU
    opts = dict(
        persistent_context=True,
        user_data_dir=PROFILE_DIR,
        headless="virtual",
        i_know_what_im_doing=True,
        block_images=True,
        firefox_user_prefs=FIREFOX_PREFS,
    )
    if IG_USER_AGENT:
        # camoufox derives the rest of the fingerprint (os, screen, fonts) from a custom UA
        opts["config"] = {"navigator.userAgent": IG_USER_AGENT,
                          "headers.User-Agent": IG_USER_AGENT}
    manager = AsyncCamoufox(**opts)
    context = await manager.__aenter__()
    state["manager"], state["context"] = manager, context
    try:
        page = await context.new_page()
        page.on("request", lambda r: asyncio.ensure_future(capture_request(r)))
        page.on("response", lambda r: asyncio.ensure_future(capture_response(r)))
        await page.goto("https://www.instagram.com/", wait_until="domcontentloaded",
                        timeout=PAGE_TIMEOUT_MS)
    except BaseException:
        await close_browser()
        raise
    state["page"] = page
    state["last_error"] = None
    state["ready"] = True


async def close_browser() -> None:
    """Close the browser through its manager, which also stops Xvfb and the playwright driver."""
    manager = state["manager"]
    state.update(manager=None, context=None, page=None, ready=False)
    if manager is None:
        return
    try:
        await asyncio.wait_for(manager.__aexit__(None, None, None), timeout=CLOSE_TIMEOUT_S)
    except Exception as e:  # noqa: BLE001 - a crashed browser fails to close; the relaunch goes on
        print(f"browser close failed: {e!r}", flush=True)


async def ensure_browser() -> None:
    """Relaunch the browser if it died (oom kill, crash); the container keeps serving."""
    page = state["page"]
    if page is not None and not page.is_closed():
        try:
            # bounded probe: a wedged page must fail here and trigger relaunch, never hang the caller
            await asyncio.wait_for(page.evaluate("() => 1"), timeout=10)
            return
        except Exception:
            pass
    # caller already holds state["lock"]; re-acquiring it here deadlocked every /fetch forever
    state["last_error"] = "browser died; relaunching"
    await close_browser()
    try:
        await launch_browser()
    except Exception as e:  # noqa: BLE001 - report everything to the caller, the next request tries again
        state["last_error"] = f"browser relaunch failed: {e}"
        raise HTTPException(503, state["last_error"])


@app.get("/healthz")
async def healthz() -> dict:
    if not state["ready"]:
        raise HTTPException(503, "browser not ready")
    return {"status": "ok"}


@app.get("/session/status")
async def status() -> dict:
    async with state["lock"]:
        # a sync checks the status first, so a dead browser has to come back here too
        await ensure_browser()
        cookies = {c["name"]: c for c in await state["context"].cookies()}
    out = {"ready": state["ready"], "last_error": state["last_error"],
           "doc_id": state["doc_id"], "asbd_id": state["asbd_id"],
           "www_claim": state["www_claim"], "fb_dtsg": state["fb_dtsg"],
           "relay_vars": len(state["relay_vars"]),
           "capture_error": state["capture_error"]}
    sid = cookies.get("sessionid")
    if not sid:
        # "rejected" is instagram's own logout; "lost" means the browser dropped the cookies and they can be restored
        out["session"] = "rejected" if REJECTED_MARK.exists() else "lost"
        print(f"session status {out['session']} cookies={len(cookies)} names={sorted(cookies)}", flush=True)
    else:
        out["session"] = "ok"
        out["sessionid_expires"] = sid.get("expires")
        out["cookies"] = len(cookies)
        if ds := cookies.get("ds_user_id"):
            out["ds_user_id"] = ds.get("value")
    return out


@app.post("/session/import")
async def session_import(request: Request) -> dict:
    raw = (await request.body()).decode()
    try:
        cookies = parse_netscape(raw)
    except ValueError as e:
        raise HTTPException(400, str(e))
    async with state["lock"]:
        await ensure_browser()
        await state["context"].clear_cookies()
        await state["context"].add_cookies(cookies)
        REJECTED_MARK.unlink(missing_ok=True)
        clear_identity()
        await navigate("https://www.instagram.com/")
        after = {c["name"]: c for c in await state["context"].cookies()}
    print(f"session import sent={len(cookies)} stored={len(after)} has_sessionid={'sessionid' in after}", flush=True)
    return {"imported": len(cookies), "status": "ok"}


@app.post("/session/clear")
async def session_clear() -> dict:
    async with state["lock"]:
        await close_browser()
        clear_identity()
        REJECTED_MARK.unlink(missing_ok=True)
        await asyncio.to_thread(shutil.rmtree, PROFILE_DIR, ignore_errors=True)
        if Path(PROFILE_DIR).exists():
            state["last_error"] = "could not delete the browser profile"
            raise HTTPException(500, state["last_error"])
        await ensure_browser()
    return {"status": "ok"}


@app.post("/fetch")
async def fetch(req: FetchReq) -> dict:
    if not is_instagram(req.url):
        raise HTTPException(400, "only instagram.com urls are allowed")
    if req.navigate and not is_instagram(req.navigate):
        raise HTTPException(400, "only instagram.com urls are allowed")
    async with state["lock"]:
        await ensure_browser()
        page = state["page"]
        try:
            if req.navigate:
                if req.body:
                    await refresh_identity(req.navigate)
                else:
                    # only a graphql body uses the identity, so a GET does not wait for one
                    await navigate(req.navigate)
            # the body was built before the navigation that harvested the fresh identity; substitute it
            body = req.body
            if body:
                if state["fb_dtsg"] and "fb_dtsg=" in body:
                    body = re.sub(r"fb_dtsg=[^&]*", "fb_dtsg=" + quote_plus(state["fb_dtsg"]), body)
                if state["doc_id"] and "doc_id=" in body:
                    body = re.sub(r"doc_id=[^&]*", "doc_id=" + state["doc_id"], body)
                if state["relay_vars"]:
                    body = merge_relay_vars(body, state["relay_vars"])
            # bound the whole in-page fetch so a stuck page returns 502 and releases the lock
            result = await asyncio.wait_for(page.evaluate(
                """async ({url, method, body, asbd, claim}) => {
                    const csrf = document.cookie.split("; ").find(c => c.startsWith("csrftoken="))?.split("=")[1] || "";
                    const headers = {};
                    headers["X-IG-App-ID"] = "936619743392459";
                    if (body) {
                        headers["Content-Type"] = "application/x-www-form-urlencoded";
                        headers["X-CSRFToken"] = csrf;
                        headers["X-Requested-With"] = "XMLHttpRequest";
                    }
                    if (asbd) { headers["X-ASBD-ID"] = asbd; }
                    if (claim) { headers["X-IG-WWW-Claim"] = claim; }
                    const r = await fetch(url, {
                        method: method,
                        credentials: "include",
                        headers: headers,
                        body: body || undefined,
                    });
                    const text = await r.text();
                    return {status: r.status, body: text,
                            www_claim: r.headers.get("x-ig-set-www-claim")};
                }""",
                {"url": req.url, "method": req.method, "body": body,
                 "asbd": state["asbd_id"], "claim": state["www_claim"]},
            ), timeout=PAGE_TIMEOUT_MS / 1000 + 5)
            if result.get("www_claim"):
                state["www_claim"] = result["www_claim"]
            state["last_error"] = None
        except Exception as e:  # noqa: BLE001 - report everything to the caller
            state["last_error"] = str(e)
            raise HTTPException(502, f"page fetch failed: {e}")
    return result
