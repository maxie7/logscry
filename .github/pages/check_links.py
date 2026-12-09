"""Offline link check for the built Pages site.

Every internal href/src/srcset must name a file inside the site, and every #fragment
must be an id on its page. Every <repo-url>/blob/main/<path> must name a file, and
every <repo-url>/tree/main/<path> a directory, in the checkout. Other external links
are skipped. A run that finds no pages or no internal links fails: a check that
checked nothing is not a pass.

Usage: python3 -I check_links.py --site _site --repo . --base-path /logscry \
           --site-url https://owner.github.io/logscry --repo-url https://github.com/owner/repo
"""

import argparse
import os
import sys
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import unquote, urljoin, urlsplit

URL_ATTRS = {"href", "src"}


class Page(HTMLParser):
    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.ids = set()
        self.urls = []

    def handle_starttag(self, tag, attrs):
        for name, value in attrs:
            if value is None:
                continue
            if name == "id" or (tag == "a" and name == "name"):
                self.ids.add(value)
            elif name in URL_ATTRS:
                self.urls.append(value.strip())
            elif name == "srcset":
                for candidate in value.split(","):
                    if candidate.strip():
                        self.urls.append(candidate.split()[0])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--site", required=True)
    ap.add_argument("--repo", required=True)
    ap.add_argument("--base-path", default="")
    ap.add_argument("--site-url", default="")
    ap.add_argument("--repo-url", required=True)
    args = ap.parse_args()

    site = Path(args.site).resolve()
    repo = Path(args.repo).resolve()
    base = args.base_path.rstrip("/")
    site_url = args.site_url.rstrip("/")
    repo_url = args.repo_url.rstrip("/")

    pages = {}
    for f in sorted(site.rglob("*.html")):
        p = Page()
        p.feed(f.read_text(encoding="utf-8"))
        pages[f.relative_to(site).as_posix()] = p

    errors = []
    n = {"internal": 0, "fragments": 0, "github": 0, "external": 0}

    def fail(page, url, why):
        errors.append(f"::error file={page}::{url}: {why}")

    def check_github(page, url):
        n["github"] += 1
        rest = urlsplit(url).path[len(urlsplit(repo_url).path):]
        kind, _, path = rest.lstrip("/").partition("/main/")
        path = unquote(path)
        target = (repo / path).resolve()
        if not path or (target != repo and repo not in target.parents):
            fail(page, url, "path outside the repository")
        elif kind == "blob" and not target.is_file():
            fail(page, url, f"no file {path} in the checkout")
        elif kind == "tree" and not target.is_dir():
            fail(page, url, f"no directory {path} in the checkout")

    def check_internal(page, url):
        n["internal"] += 1
        if site_url and (url == site_url or url.startswith(site_url + "/")):
            url = base + (url[len(site_url):] or "/")
        page_url = f"{base}/{page}"
        parts = urlsplit(urljoin(page_url, url))
        path = unquote(parts.path)
        if not (path == base or path.startswith(base + "/")):
            fail(page, url, f"outside the site's base path {base or '/'}")
            return
        rel = path[len(base):].lstrip("/")
        if rel == "" or rel.endswith("/"):
            rel += "index.html"
        elif (site / rel).is_dir():
            rel += "/index.html"
        if not (site / rel).is_file():
            fail(page, url, f"no file {rel} in the site")
            return
        if parts.fragment:
            n["fragments"] += 1
            frag = unquote(parts.fragment)
            if rel not in pages:
                fail(page, url, f"fragment on {rel}, which is not a page")
            elif frag not in pages[rel].ids:
                fail(page, url, f"no id {frag!r} on {rel}")

    for page, p in pages.items():
        for url in p.urls:
            low = url.lower()
            if url.startswith((repo_url + "/blob/main/", repo_url + "/tree/main/")):
                check_github(page, url)
            elif site_url and (url == site_url or url.startswith(site_url + "/")):
                check_internal(page, url)
            elif low.startswith("//") or ":" in low.split("/", 1)[0]:
                n["external"] += 1
            elif url in ("", "#"):
                continue
            else:
                check_internal(page, url)

    summary = (
        f"{len(pages)} pages, {n['internal']} internal links ({n['fragments']} with a fragment), "
        f"{n['github']} GitHub blob/tree links, {n['external']} other external links skipped, "
        f"{len(errors)} broken"
    )
    if not pages or n["internal"] == 0:
        errors.append("::error::checked nothing: no pages or no internal links found")
    for e in errors:
        print(e)
    print(summary)
    if os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(os.environ["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as s:
            s.write(f"Link check: {summary}\n")
    return 1 if errors else 0


if __name__ == "__main__":
    sys.exit(main())
