"""Connect Playwright to a Docker Browser sandbox over CDP.

Usage:
    export DOCKER_BROWSER_URL=http://127.0.0.1:8000
    export DOCKER_BROWSER_TOKEN=your-admin-token
    python examples/playwright_connect.py https://example.com

Requires:
    pip install playwright httpx
"""

from __future__ import annotations

import os
import sys
import time

import httpx
from playwright.sync_api import sync_playwright

BASE_URL = os.environ.get("DOCKER_BROWSER_URL", "http://127.0.0.1:8000").rstrip("/")
TOKEN = os.environ.get("DOCKER_BROWSER_TOKEN", "dev-admin-token")
HEADERS = {"Authorization": f"Bearer {TOKEN}"}


def main() -> None:
    url = sys.argv[1] if len(sys.argv) > 1 else "https://example.com"

    with httpx.Client(base_url=BASE_URL, headers=HEADERS, timeout=60) as client:
        sandbox = client.post("/api/sandboxes", json={"url": url}).raise_for_status().json()
        sandbox_id = sandbox["id"]
        print(f"Created sandbox {sandbox_id} ({sandbox['name']})")
        try:
            ticket = (
                client.post(f"/api/sandboxes/{sandbox_id}/cdp/ticket", json={})
                .raise_for_status()
                .json()
            )
            print(f"Connecting Playwright to {sandbox_id} over CDP...")
            with sync_playwright() as playwright:
                browser = playwright.chromium.connect_over_cdp(ticket["cdp_url"])
                context = browser.contexts[0]
                page = context.pages[0] if context.pages else context.new_page()
                page.goto(url, wait_until="domcontentloaded", timeout=30_000)
                time.sleep(1)
                title = page.title()
                print(f"Page title: {title!r}")
                print(f"Page URL:   {page.url}")
                print(f"PDF/PNG screenshot: {len(page.screenshot())} bytes")
                browser.close()
        finally:
            client.delete(f"/api/sandboxes/{sandbox_id}").raise_for_status()
            print(f"Deleted sandbox {sandbox_id}")


if __name__ == "__main__":
    main()
