#!/usr/bin/env python3
"""Create a draft GitHub release and upload its assets (standard library only).

    GITHUB_TOKEN=... python3 scripts/github_release.py REPO TAG COMMIT DIR

The release is always a draft: a maintainer signs SHA256SUMS locally and
publishes it with scripts/publish-release.sh. Refuses to touch a tag that
already has a release.
"""
import json
import os
from pathlib import Path
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

API = "https://api.github.com"


def call(method, url, token, data=None, content_type="application/json"):
    req = urllib.request.Request(url, data=data, method=method, headers={
        "Authorization": f"Bearer {token}", "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28", "User-Agent": "runner-orchard-release",
        "Content-Type": content_type})
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            body = resp.read()
            return resp.status, json.loads(body) if body else None
    except urllib.error.HTTPError as e:
        return e.code, None


def main():
    if len(sys.argv) != 5:
        sys.exit(__doc__)
    repo, tag, commit, directory = sys.argv[1:]
    token = os.environ.get("GITHUB_TOKEN")
    if not token:
        sys.exit("GITHUB_TOKEN is required")
    if not re.fullmatch(r"[\w.-]+/[\w.-]+", repo) or not re.fullmatch(r"v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?", tag) \
            or not re.fullmatch(r"[0-9a-f]{40}", commit):
        sys.exit("invalid repository, tag or commit")
    assets = sorted(p for p in Path(directory).iterdir() if p.is_file())
    if not any(p.name == "SHA256SUMS" for p in assets):
        sys.exit("SHA256SUMS missing")
    status, _ = call("GET", f"{API}/repos/{repo}/releases/tags/{tag}", token)
    if status != 404:
        sys.exit(f"{tag} already has a release (HTTP {status}); refusing to modify it")
    status, release = call("POST", f"{API}/repos/{repo}/releases", token, json.dumps({
        "tag_name": tag, "target_commitish": commit, "name": tag, "draft": True,
        "body": f"Built from {commit}. Unsigned draft: verify and sign with scripts/publish-release.sh {tag}.",
    }).encode())
    if status != 201:
        sys.exit(f"cannot create draft release (HTTP {status})")
    upload = release["upload_url"].split("{", 1)[0]
    for path in assets:
        url = upload + "?" + urllib.parse.urlencode({"name": path.name})
        status, _ = call("POST", url, token, path.read_bytes(), "application/octet-stream")
        if status != 201:
            sys.exit(f"upload of {path.name} failed (HTTP {status}); draft {release['html_url']} is incomplete")
        print(f"uploaded {path.name}")
    print(f"Draft release: {release['html_url']}")


if __name__ == "__main__":
    main()
