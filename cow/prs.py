"""PR state for many branches in one GitHub GraphQL call."""
from __future__ import annotations

import calendar
import json
import os
import time
from typing import Dict, List

from .config import Repo
from .util import run, write_json


def lookup(repo: Repo, branches: List[str]) -> Dict[str, Dict]:
    """branch -> its newest PR {number, state, headRefOid, mergedAt, closedAt, url}."""
    branches = sorted({b for b in branches if b})
    if not branches:
        return {}
    owner, name = repo.github.split("/", 1)
    out: Dict[str, Dict] = {}
    for i in range(0, len(branches), 60):  # stay well under GraphQL's node limits
        chunk = branches[i:i + 60]
        fields = []
        for j, b in enumerate(chunk):
            fields.append(
                f'b{j}: pullRequests(headRefName: {json.dumps(b)}, first: 1, '
                'orderBy: {field: CREATED_AT, direction: DESC}) '
                '{ nodes { number state headRefOid mergedAt closedAt url } }')
        q = f'query {{ repository(owner: {json.dumps(owner)}, name: {json.dumps(name)}) {{ {" ".join(fields)} }} }}'
        p = run(["gh", "api", "graphql", "-f", f"query={q}"], timeout=60)
        data = json.loads(p.stdout)["data"]["repository"]
        for j, b in enumerate(chunk):
            nodes = (data.get(f"b{j}") or {}).get("nodes") or []
            if nodes:
                out[b] = nodes[0]
    return out


def save(repo: Repo, branches: Dict[str, Dict]) -> None:
    write_json(os.path.join(repo.state, "prs.json"), {"at": int(time.time()), "branches": branches})


def ended_at(pr: Dict) -> float:
    """When a merged or closed PR ended (epoch seconds); 0 when open or unknown."""
    ts = pr.get("mergedAt") or pr.get("closedAt")
    if not ts or pr.get("state") == "OPEN":
        return 0
    return calendar.timegm(time.strptime(ts, "%Y-%m-%dT%H:%M:%SZ"))
