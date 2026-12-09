#!/usr/bin/env python3
"""Check that the deployed wiki serves the pinned release, without a browser cookie."""
import argparse
import http.cookiejar
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from http.cookies import SimpleCookie


TAG = re.compile(r"v(\d+)\.(\d+)\.(\d+)")


def tag_parts(tag):
    match = TAG.fullmatch(tag)
    if not match:
        raise ValueError(f"not a stable release tag: {tag}")
    return tuple(map(int, match.groups()))


def previous_line(tag, available_tags):
    target = tag_parts(tag)[:2]
    older = [(tag_parts(item), item) for item in available_tags if TAG.fullmatch(item)]
    return max((entry for entry in older if entry[0][:2] < target), default=((), None))[1]


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def check(base, tag, expected_pin=None):
    major, minor, _ = tag_parts(tag)
    line = f"v{major}.{minor}"
    cookies = http.cookiejar.CookieJar()
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPCookieProcessor(cookies))
    try:
        opener.open(f"{base}/?version={tag}", timeout=15).close()
    except urllib.error.HTTPError as error:
        with error:
            if error.code not in (302, 307, 308):
                raise
            cookie = SimpleCookie()
            for header in error.headers.get_all("Set-Cookie", []):
                cookie.load(header)
            if "docs-version" not in cookie or cookie["docs-version"].value != line:
                raise ValueError(f"{tag}: selector did not set docs-version={line}") from None
    else:
        raise ValueError(f"{tag}: selector did not redirect")

    def read_setup(url):
        with urllib.request.urlopen(url, timeout=15) as response:
            if response.status != 200 or response.headers.get_content_type() != "text/markdown":
                raise ValueError(f"{tag}: Setup did not return Markdown")
            body = response.read().decode()
        if not body.startswith("# GoDoxy: Setup\n"):
            raise ValueError(f"{tag}: Setup content was not served")
        return body

    direct = read_setup(f"{base}/v/{line}/llms.mdx/docs/godoxy/Setup")
    if expected_pin:
        source = f"Source: https://raw.githubusercontent.com/yusing/godoxy-wiki/{expected_pin}/content/docs/godoxy/Setup.mdx"
        if source not in direct.splitlines():
            raise ValueError(f"{tag}: Setup was not served from the tag's wiki pin")
    with opener.open(f"{base}/docs/godoxy/Setup.mdx", timeout=15) as response:
        selected = response.read().decode()
    if selected != direct:
        raise ValueError(f"{tag}: cookie-selected Setup differs from the explicit version")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tag")
    parser.add_argument("wiki_pin")
    parser.add_argument("--base-url", default="https://docs.godoxy.dev")
    parser.add_argument("--attempts", type=int, default=1)
    parser.add_argument("--delay", type=int, default=15)
    args = parser.parse_args()
    tag_parts(args.tag)
    if not re.fullmatch(r"[a-f0-9]{40}", args.wiki_pin):
        parser.error("wiki_pin must be a full Git SHA")
    if args.attempts < 1 or args.delay < 0:
        parser.error("attempts must be positive and delay nonnegative")
    tags = subprocess.check_output(["git", "tag", "--list"], text=True).splitlines()
    control = previous_line(args.tag, tags)
    base = args.base_url.rstrip("/")
    for attempt in range(args.attempts):
        try:
            check(base, args.tag, args.wiki_pin)
            if control:
                check(base, control)
        except (OSError, ValueError) as error:
            print(f"Attempt {attempt + 1}/{args.attempts}: {error}", file=sys.stderr)
            if attempt + 1 == args.attempts:
                return 1
            time.sleep(args.delay)
        else:
            print(f"Verified docs for {args.tag} at {args.wiki_pin}" + (f"; {control} still works." if control else "."))
            return 0
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
