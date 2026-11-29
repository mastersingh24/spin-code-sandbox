#!/usr/bin/env python3
"""Compare ts/py/go sandboxes: size, startup, idle RSS, latency, CPU, concurrency.

Usage: bench.py <spin-binary> <name>=<composed.wasm>:<route-prefix> ...
Each sandbox runs in its own `spin up` process so RSS is attributable.
"""
import json, os, socket, statistics, subprocess, sys, tempfile, threading, time, urllib.request

PROGS = {
    "hello": {
        "ts": "console.log(6 * 7)",
        "py": "print(6 * 7)",
        "go": 'package main\n\nimport "fmt"\n\nfunc main() { fmt.Println(6 * 7) }\n',
    },
    "fib27": {
        "ts": "function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2) }\nconsole.log(fib(27))",
        "py": "def fib(n):\n    return n if n < 2 else fib(n - 1) + fib(n - 2)\nprint(fib(27))",
        "go": 'package main\n\nimport "fmt"\n\nfunc fib(n int) int {\n\tif n < 2 {\n\t\treturn n\n\t}\n\treturn fib(n-1) + fib(n-2)\n}\n\nfunc main() { fmt.Println(fib(27)) }\n',
    },
    "json10k": {
        "ts": "const a = []; for (let i = 0; i < 10000; i++) a.push({ id: i, name: 'n' + i, tags: ['x', 'y'] });\n"
              "const s = JSON.stringify(a); console.log(JSON.parse(s).length, s.length)",
        "py": "import json\na = [{'id': i, 'name': 'n' + str(i), 'tags': ['x', 'y']} for i in range(10000)]\n"
              "s = json.dumps(a, separators=(',', ':'))\nprint(len(json.loads(s)), len(s))",
        "go": 'package main\n\nimport (\n\t"encoding/json"\n\t"fmt"\n\t"strconv"\n)\n\n'
              'type Item struct {\n\tID   int      `json:"id"`\n\tName string   `json:"name"`\n\tTags []string `json:"tags"`\n}\n\n'
              'func main() {\n\ta := make([]Item, 0, 10000)\n\tfor i := 0; i < 10000; i++ {\n'
              '\t\ta = append(a, Item{ID: i, Name: "n" + strconv.Itoa(i), Tags: []string{"x", "y"}})\n\t}\n'
              '\ts, _ := json.Marshal(a)\n\tvar b []Item\n\tjson.Unmarshal(s, &b)\n\tfmt.Println(len(b), len(s))\n}\n',
    },
}


def tree_rss_kb(root):
    """RSS (kB) summed over root and all descendants."""
    kids = {}
    for p in os.listdir("/proc"):
        if not p.isdigit():
            continue
        try:
            with open(f"/proc/{p}/stat") as f:
                ppid = int(f.read().rsplit(")", 1)[1].split()[1])
            kids.setdefault(ppid, []).append(int(p))
        except (OSError, IndexError, ValueError):
            pass
    total, stack = 0, [root]
    while stack:
        pid = stack.pop()
        try:
            with open(f"/proc/{pid}/status") as f:
                for line in f:
                    if line.startswith("VmRSS:"):
                        total += int(line.split()[1])
        except OSError:
            pass
        stack.extend(kids.get(pid, []))
    return total


def free_port():
    s = socket.socket(); s.bind(("127.0.0.1", 0)); p = s.getsockname()[1]; s.close(); return p


def post(url, code, sid="bench"):
    body = json.dumps({"code": code, "sandboxId": sid}).encode()
    req = urllib.request.Request(url, data=body, method="POST", headers={"content-type": "application/json"})
    t0 = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=180) as r:
            out = r.read(); status = r.status
    except urllib.error.HTTPError as e:
        out = e.read(); status = e.code
    return time.perf_counter() - t0, status, out


def pct(xs, p):
    xs = sorted(xs); return xs[min(len(xs) - 1, int(round(p / 100 * (len(xs) - 1))))]


def concurrent(url, code, conc, per_worker, pid):
    lat, bad, peak, stop = [], [], [0], [False]

    def sampler():
        while not stop[0]:
            peak[0] = max(peak[0], tree_rss_kb(pid)); time.sleep(0.02)

    def worker(i):
        for _ in range(per_worker):
            dt, st, out = post(url, code, f"c{i}")
            lat.append(dt)
            if st != 200:
                bad.append(st)

    base = tree_rss_kb(pid)
    s = threading.Thread(target=sampler); s.start()
    t0 = time.perf_counter()
    ts = [threading.Thread(target=worker, args=(i,)) for i in range(conc)]
    [t.start() for t in ts]; [t.join() for t in ts]
    wall = time.perf_counter() - t0
    stop[0] = True; s.join()
    return {
        "conc": conc, "n": len(lat), "p50_ms": round(pct(lat, 50) * 1000), "p95_ms": round(pct(lat, 95) * 1000),
        "rps": round(len(lat) / wall, 1), "errors": len(bad),
        "base_rss_mb": round(base / 1024), "peak_rss_mb": round(peak[0] / 1024),
        "mb_per_inflight": round((peak[0] - base) / 1024 / conc, 1),
    }


def bench(spin, name, wasm, prefix):
    lang = name.split("-")[0]
    port = free_port()
    d = tempfile.mkdtemp(prefix=f"bench-{name}-")
    with open(f"{d}/spin.toml", "w") as f:
        f.write(f'''spin_manifest_version = 2
[application]
name = "bench-{name}"
version = "0.0.1"
[variables]
log_level = {{ default = "warn" }}
[[trigger.http]]
route = "/{prefix}/..."
component = "sb"
[component.sb]
source = "{wasm}"
key_value_stores = ["default"]
allowed_outbound_hosts = ["https://*:*", "http://*:*"]
[component.sb.variables]
log_level = "{{{{log_level}}}}"
''')
    log = open(f"{d}/spin.log", "w")
    t0 = time.perf_counter()
    proc = subprocess.Popen([spin, "up", "-f", f"{d}/spin.toml", "--listen", f"127.0.0.1:{port}"],
                            stdout=log, stderr=subprocess.STDOUT, cwd=d, start_new_session=True)
    url = f"http://127.0.0.1:{port}/{prefix}/run"
    res = {"name": name, "size_mb": round(os.path.getsize(wasm) / 1e6, 1)}
    try:
        while True:
            try:
                socket.create_connection(("127.0.0.1", port), timeout=0.2).close(); break
            except OSError:
                if proc.poll() is not None or time.perf_counter() - t0 > 600:
                    raise RuntimeError(f"spin failed to start; see {d}/spin.log")
                time.sleep(0.05)
        res["startup_s"] = round(time.perf_counter() - t0, 2)
        time.sleep(1)
        res["idle_rss_mb"] = round(tree_rss_kb(proc.pid) / 1024)
        first, st, out = post(url, PROGS["hello"][lang])
        res["first_req_ms"] = round(first * 1000)
        res["hello_out"] = out[:120].decode(errors="replace")
        for _ in range(3):
            post(url, PROGS["hello"][lang])
        for prog, n in (("hello", 30), ("fib27", 5), ("json10k", 10)):
            lat, outs = [], set()
            for _ in range(n):
                dt, st, out = post(url, PROGS[prog][lang])
                lat.append(dt); outs.add((st, out[:100].decode(errors="replace")))
            res[f"{prog}_p50_ms"] = round(statistics.median(lat) * 1000)
            res[f"{prog}_p95_ms"] = round(pct(lat, 95) * 1000)
            res[f"{prog}_samples"] = sorted(outs)[:2]
        res["conc8"] = concurrent(url, PROGS["hello"][lang], 8, 10, proc.pid)
        res["conc32"] = concurrent(url, PROGS["hello"][lang], 32, 10, proc.pid)
        res["rss_after_mb"] = round(tree_rss_kb(proc.pid) / 1024)
    finally:
        os.killpg(proc.pid, 15)
        try:
            proc.wait(10)
        except subprocess.TimeoutExpired:
            os.killpg(proc.pid, 9); proc.wait()
    return res


if __name__ == "__main__":
    spin = sys.argv[1]
    for arg in sys.argv[2:]:
        name, rest = arg.split("=", 1)
        wasm, prefix = rest.rsplit(":", 1)
        r = bench(spin, name, os.path.abspath(wasm), prefix)
        print(json.dumps(r), flush=True)
