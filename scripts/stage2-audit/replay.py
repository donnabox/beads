"""Replay bd command shapes over BDP and record which asbuilt operations each makes.

Stage 2 design audit (donnabox/beads#392). For every shape in the served
corpus (backend/http/corpus/testdata/corpus.yaml) plus the extra probes below,
this runs the shape's setup and then its args with a bd workspace connected
over BDP (`bd connect <proxy>/v-bdp --protocol bdp`) to a fresh `bd serve`.
A recording proxy in front of bd serve logs every request under the label of
the step that made it. A call's path, /v-bdp/sys/packages/asbuilt/<op>/-/call,
names the asbuilt operation it carries.

Usage: replay.py <bd binary> <beads checkout> <work dir>
Writes <work dir>/calls.jsonl: one line per request {label, step, method, path, status}.
"""

import http.client
import http.server
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import threading
import time

BD, ROOT, WORK = sys.argv[1], sys.argv[2], sys.argv[3]
CORPUS = os.path.join(ROOT, "backend/http/corpus/testdata/corpus.yaml")

# Commands no corpus shape runs, chosen to reach every asbuilt operation that
# has a CLI caller, and the everyday commands gc does not issue. Each owns its
# ids (aud-*), created in its setup.
EXTRAS = [
    {"id": "x-remember", "args": ["remember", "audit memory one", "--key", "e2e-aud-k1", "--json"]},
    {"id": "x-memories", "setup": [["remember", "audit memory two", "--key", "e2e-aud-k2"]], "args": ["memories", "--json"]},
    {"id": "x-recall", "setup": [["remember", "audit memory three", "--key", "e2e-aud-k3"]], "args": ["recall", "e2e-aud-k3", "--json"]},
    {"id": "x-forget", "setup": [["remember", "audit memory four", "--key", "e2e-aud-k4"]], "args": ["forget", "e2e-aud-k4", "--json"]},
    {"id": "x-config-list", "args": ["config", "list", "--json"]},
    {"id": "x-config-unset", "setup": [["config", "set", "aud.key", "v"]], "args": ["config", "unset", "aud.key", "--json"]},
    {"id": "x-stats", "args": ["stats", "--json"]},
    {"id": "x-status", "args": ["status", "--json"]},
    {"id": "x-context", "args": ["context", "--json"]},
    {"id": "x-dep-cycles", "args": ["dep", "cycles", "--json"]},
    {"id": "x-dep-tree", "setup": [["create", "aud tree a", "--id", "e2e-aud-ta"], ["create", "aud tree b", "--id", "e2e-aud-tb"], ["dep", "add", "e2e-aud-ta", "e2e-aud-tb"]], "args": ["dep", "tree", "e2e-aud-ta", "--json"]},
    {"id": "x-dep-add", "setup": [["create", "aud dep a", "--id", "e2e-aud-da"], ["create", "aud dep b", "--id", "e2e-aud-db"]], "args": ["dep", "add", "e2e-aud-da", "e2e-aud-db", "--json"]},
    {"id": "x-dep-remove", "setup": [["create", "aud rm a", "--id", "e2e-aud-ra"], ["create", "aud rm b", "--id", "e2e-aud-rb"], ["dep", "add", "e2e-aud-ra", "e2e-aud-rb"]], "args": ["dep", "remove", "e2e-aud-ra", "e2e-aud-rb", "--json"]},
    {"id": "x-blocked", "args": ["blocked", "--json"]},
    {"id": "x-blocked-flags", "args": ["blocked", "--flags", "--json"]},
    {"id": "x-ready", "args": ["ready", "--json"]},
    {"id": "x-ready-claim", "setup": [["create", "aud claimable", "--id", "e2e-aud-rc", "-p", "0"]], "args": ["ready", "--claim", "--json"]},
        {"id": "x-claim", "setup": [["create", "aud claim", "--id", "e2e-aud-cl"]], "args": ["update", "e2e-aud-cl", "--claim", "--json"]},
    {"id": "x-unclaim", "setup": [["create", "aud unclaim", "--id", "e2e-aud-uc"], ["update", "e2e-aud-uc", "--claim"]], "args": ["unclaim", "e2e-aud-uc", "--json"]},
    {"id": "x-heartbeat", "setup": [["create", "aud hb", "--id", "e2e-aud-hb"], ["update", "e2e-aud-hb", "--claim"]], "args": ["heartbeat", "e2e-aud-hb", "--json"]},
    {"id": "x-reclaim", "args": ["reclaim", "--json"]},
    {"id": "x-close", "setup": [["create", "aud close", "--id", "e2e-aud-c1"]], "args": ["close", "e2e-aud-c1", "--json"]},
    {"id": "x-close-many", "setup": [["create", "aud close a", "--id", "e2e-aud-c2"], ["create", "aud close b", "--id", "e2e-aud-c3"]], "args": ["close", "e2e-aud-c2", "e2e-aud-c3", "--json"]},
    {"id": "x-reopen", "setup": [["create", "aud reopen", "--id", "e2e-aud-ro"], ["close", "e2e-aud-ro"]], "args": ["reopen", "e2e-aud-ro", "--json"]},
    {"id": "x-comment", "setup": [["create", "aud comment", "--id", "e2e-aud-cm"]], "args": ["comments", "add", "e2e-aud-cm", "hello", "--json"]},
    {"id": "x-comments", "setup": [["create", "aud comments", "--id", "e2e-aud-cs"], ["comments", "add", "e2e-aud-cs", "hi"]], "args": ["comments", "e2e-aud-cs", "--json"]},
    {"id": "x-label-add", "setup": [["create", "aud label", "--id", "e2e-aud-lb"]], "args": ["label", "add", "e2e-aud-lb", "x", "--json"]},
    {"id": "x-label-remove", "setup": [["create", "aud label rm", "--id", "e2e-aud-lr", "-l", "x"]], "args": ["label", "remove", "e2e-aud-lr", "x", "--json"]},
    {"id": "x-label-list", "setup": [["create", "aud label ls", "--id", "e2e-aud-ll", "-l", "x"]], "args": ["label", "list", "e2e-aud-ll", "--json"]},
    {"id": "x-create", "args": ["create", "aud plain create", "--json"]},
    {"id": "x-create-file", "setup": [], "args": ["create", "--file", "{auditfile:plan.md}", "--json"]},
    {"id": "x-show", "setup": [["create", "aud show", "--id", "e2e-aud-sh"]], "args": ["show", "e2e-aud-sh", "--json"]},
    {"id": "x-show-many", "setup": [["create", "aud show a", "--id", "e2e-aud-s1"], ["create", "aud show b", "--id", "e2e-aud-s2"]], "args": ["show", "e2e-aud-s1", "e2e-aud-s2", "--json"]},
    {"id": "x-update", "setup": [["create", "aud update", "--id", "e2e-aud-up"]], "args": ["update", "e2e-aud-up", "--title", "new", "--json"]},
    {"id": "x-delete", "setup": [["create", "aud delete", "--id", "e2e-aud-de"]], "args": ["delete", "e2e-aud-de", "--force", "--json"]},
    {"id": "x-list", "args": ["list", "--json"]},
    {"id": "x-search", "args": ["search", "audit", "--json"]},
    {"id": "x-count", "args": ["count", "--json"]},
    {"id": "x-query", "args": ["query", "status=open", "--json"]},
    {"id": "x-history", "setup": [["create", "aud hist", "--id", "e2e-aud-hi"]], "args": ["history", "e2e-aud-hi", "--json"]},
    {"id": "x-events", "args": ["events", "tail", "--json", "--limit", "5"]},
    {"id": "x-purge", "args": ["purge", "--dry-run", "--json"]},
    {"id": "x-export", "args": ["export", "--json"]},
    {"id": "x-import", "setup": [["export", "-o", "{work:exp.jsonl}"]], "args": ["import", "{work:exp.jsonl}", "--dry-run", "--json"]},
        {"id": "x-health", "args": ["ping", "--json"]},
    {"id": "x-children", "args": ["children", "e2e-ep", "--json"]},
    {"id": "x-epic-status", "args": ["epic", "status", "--json"]},
    {"id": "x-stale", "args": ["stale", "--json"]},
    {"id": "x-orphans", "args": ["orphans", "--json"]},
    {"id": "x-duplicates", "args": ["duplicates", "--json"]},
    {"id": "x-lint", "args": ["lint", "--json"]},
    {"id": "x-defer", "setup": [["create", "aud defer", "--id", "e2e-aud-df"]], "args": ["defer", "e2e-aud-df", "--until", "2027-01-01", "--json"]},
    {"id": "x-undefer", "setup": [["create", "aud undefer", "--id", "e2e-aud-ud"], ["defer", "e2e-aud-ud", "--until", "2027-01-01"]], "args": ["undefer", "e2e-aud-ud", "--json"]},
    {"id": "x-set-state", "setup": [["create", "aud state", "--id", "e2e-aud-st"]], "args": ["set-state", "e2e-aud-st", "mode=fast", "--json"]},
    {"id": "x-state", "setup": [["create", "aud state2", "--id", "e2e-aud-s3"]], "args": ["state", "e2e-aud-s3", "mode", "--json"]},
    {"id": "x-graph", "args": ["graph", "e2e-ep", "--json"]},
    {"id": "x-find-dup", "args": ["find-duplicates", "--json"]},
]


# --- a small YAML subset: corpus.yaml's flow sequences and block scalars ---

def parse_flow(s, i=0):
    """Parse a YAML flow sequence of scalars and sequences at s[i]; return (value, next index)."""
    assert s[i] == "[", s[i:i + 40]
    i += 1
    out = []
    while True:
        while s[i] in " ,":
            i += 1
        if s[i] == "]":
            return out, i + 1
        if s[i] == "[":
            v, i = parse_flow(s, i)
            out.append(v)
        elif s[i] in "\"'":
            q = s[i]
            j = i + 1
            buf = ""
            while s[j] != q:
                if q == '"' and s[j] == "\\":
                    nxt = s[j + 1]
                    buf += {"n": "\n", "t": "\t", '"': '"', "\\": "\\"}.get(nxt, nxt)
                    j += 2
                    continue
                buf += s[j]
                j += 1
            out.append(buf)
            i = j + 1
        else:
            j = i
            while s[j] not in ",]":
                j += 1
            out.append(s[i:j].strip())
            i = j


def load_corpus():
    lines = open(CORPUS).read().split("\n")
    files, seed, shapes = {}, [], []
    section = None
    i = 0
    cur = None
    while i < len(lines):
        ln = lines[i]
        m = re.match(r"^([a-z_]+):\s*$", ln)
        if m:
            section = m.group(1)
            i += 1
            continue
        if section == "files":
            m = re.match(r"^  - name: (\S+)", ln)
            if m:
                cur = m.group(1)
            elif cur and re.match(r"^    content: \|", ln):
                body = []
                i += 1
                while i < len(lines) and (lines[i].startswith("      ") or lines[i] == ""):
                    body.append(lines[i][6:])
                    i += 1
                files[cur] = "\n".join(body).rstrip() + "\n"
                continue
        elif section == "seed":
            m = re.match(r"^  - (\[.*\])\s*$", ln)
            if m:
                seed.append(parse_flow(m.group(1))[0])
        elif section == "shapes":
            m = re.match(r"^  - id: (\S+)", ln)
            if m:
                cur = {"id": m.group(1)}
                shapes.append(cur)
            elif cur is not None:
                m = re.match(r"^    (args|setup|stdin): (.*)$", ln)
                if m:
                    k, v = m.group(1), m.group(2)
                    if k == "stdin":
                        cur[k] = parse_flow("[" + v + "]")[0][0]
                    else:
                        cur[k] = parse_flow(v)[0]
        i += 1
    return files, seed, shapes


# --- the recording proxy ---

LOG = []
LABEL = {"label": "boot", "step": "boot"}
LOCK = threading.Lock()


def make_proxy(upstream_port):
    class H(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *a):
            pass

        def _do(self):
            n = int(self.headers.get("Content-Length") or 0)
            body = self.rfile.read(n) if n else None
            conn = http.client.HTTPConnection("127.0.0.1", upstream_port, timeout=120)
            hdrs = {k: v for k, v in self.headers.items() if k.lower() not in ("host", "connection")}
            conn.request(self.command, self.path, body=body, headers=hdrs)
            resp = conn.getresponse()
            data = resp.read()
            with LOCK:
                LOG.append({**LABEL, "method": self.command, "path": self.path, "status": resp.status})
            self.send_response(resp.status)
            for k, v in resp.getheaders():
                if k.lower() not in ("transfer-encoding", "connection", "content-length"):
                    self.send_header(k, v)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
            conn.close()

        do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = _do

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv.server_address[1]


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def main():
    files, seed, shapes = load_corpus()
    if os.path.exists(WORK):
        shutil.rmtree(WORK)
    svc, cli, assets = (os.path.join(WORK, d) for d in ("service", "client", "assets"))
    for d in (svc, cli, assets):
        os.makedirs(d)
    for name, content in files.items():
        open(os.path.join(assets, name), "w").write(content)
    open(os.path.join(assets, "plan.md"), "w").write("## aud file one\n\n## aud file two\n")
    env = {**os.environ, "BEADS_ACTOR": "worker", "CLAUDE_SESSION_ID": "stage2-audit", "NO_COLOR": "1"}

    def bd(args, cwd, stdin=None, timeout=120):
        p = subprocess.run([BD] + args, cwd=cwd, env=env, input=stdin, capture_output=True, text=True, timeout=timeout)
        return p.returncode, p.stdout, p.stderr

    rc, o, e = bd(["init", "-p", "e2e", "--server", "--non-interactive", "--skip-hooks", "--skip-agents", "-q"], svc)
    assert rc == 0, e
    port = free_port()
    serve = subprocess.Popen([BD, "serve", "--protocol", "bdp", "--addr", f"127.0.0.1:{port}"], cwd=svc, env=env,
                             stdout=open(os.path.join(WORK, "serve.log"), "w"), stderr=subprocess.STDOUT)
    for _ in range(100):
        try:
            socket.create_connection(("127.0.0.1", port), 0.2).close()
            break
        except OSError:
            time.sleep(0.1)
    pport = make_proxy(port)
    results = []
    try:
        rc, o, e = bd(["connect", f"http://127.0.0.1:{pport}/v-bdp", "--protocol", "bdp", "--json"], cli)
        assert rc == 0, e

        def expand(args):
            out = []
            for a in args:
                a = re.sub(r"\{file:([^}]+)\}", lambda m: os.path.join(assets, m.group(1)), a)
                a = re.sub(r"\{auditfile:([^}]+)\}", lambda m: os.path.join(assets, m.group(1)), a)
                a = re.sub(r"\{work:([^}]+)\}", lambda m: os.path.join(WORK, m.group(1)), a)
                a = re.sub(r"\{rev:[^}]+\}", "0", a)
                out.append(a)
            return out

        def step(label, kind, args, stdin=None):
            global LABEL
            LABEL = {"label": label, "step": kind}
            if any("bulk-" in a for a in args):
                return None
            rc, o, e = bd(expand(args), cli, stdin)
            if os.environ.get("ONLY"):
                print(f"--- {label} {kind} {args} exit {rc}\n{o.strip()[:600]}\n{e.strip()[:600]}")
            return rc, e.strip().splitlines()[-1:] if rc else []

        only = set(filter(None, os.environ.get("ONLY", "").split(",")))
        if not only:
            for args in seed:
                step("seed", "seed", args)
        for s in shapes + EXTRAS:
            if only and s["id"] not in only:
                continue
            for su in s.get("setup", []):
                step(s["id"], "setup", su)
            r = step(s["id"], "run", s.get("args", []), s.get("stdin"))
            results.append({"id": s["id"], "args": s.get("args", []), "exit": r[0] if r else None,
                             "err": r[1] if r else []})
    finally:
        serve.terminate()
        serve.wait()
    with open(os.path.join(WORK, "calls.jsonl"), "w") as f:
        for rec in LOG:
            f.write(json.dumps(rec) + "\n")
    json.dump(results, open(os.path.join(WORK, "results.json"), "w"), indent=1)
    print(f"{len(results)} shapes run, {len(LOG)} requests recorded, "
          f"{sum(1 for r in results if r['exit'])} shapes exited nonzero")


main()
