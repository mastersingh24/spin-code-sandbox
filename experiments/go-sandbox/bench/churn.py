"""Run a Go program N-way concurrent under the 512 MiB instance cap; report traps and memory.

Usage: churn.py <spin> <wasm> <prog.go> <conc>
"""
import os, socket, subprocess, sys, tempfile, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from bench import free_port, post, tree_rss_kb

spin, wasm, prog, conc = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
code = open(prog).read()
port = free_port()
d = tempfile.mkdtemp()
with open(f"{d}/spin.toml", "w") as f:
    f.write(f'spin_manifest_version = 2\n[application]\nname="c"\nversion="0.0.1"\n'
            f'[[trigger.http]]\nroute="/go/..."\ncomponent="sb"\n'
            f'[component.sb]\nsource="{wasm}"\nkey_value_stores=["default"]\n')
p = subprocess.Popen([spin, "up", "-f", f"{d}/spin.toml", "--listen", f"127.0.0.1:{port}",
                      "--max-instance-memory", "536870912"],
                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, cwd=d, start_new_session=True)
try:
    while True:
        try:
            socket.create_connection(("127.0.0.1", port), 0.2).close()
            break
        except OSError:
            time.sleep(0.05)
    time.sleep(1)
    import threading
    url = f"http://127.0.0.1:{port}/go/run"
    results, peak, stop = [], [0], [False]

    def sampler():
        while not stop[0]:
            peak[0] = max(peak[0], tree_rss_kb(p.pid))
            time.sleep(0.05)

    def worker(i):
        dt, st, out = post(url, code, f"churn{i}")
        results.append((dt, st, out[:80]))

    base = tree_rss_kb(p.pid)
    s = threading.Thread(target=sampler); s.start()
    ts = [threading.Thread(target=worker, args=(i,)) for i in range(conc)]
    [t.start() for t in ts]; [t.join() for t in ts]
    stop[0] = True; s.join()
    lat = sorted(r[0] for r in results)
    ok = sum(1 for r in results if r[1] == 200 and b'"error":null' in r[2])
    traps = sum(1 for r in results if r[1] == 500 and not r[2].strip())
    print(f"conc={conc} ok={ok} empty500_traps={traps} other={conc - ok - traps} "
          f"p50={lat[len(lat)//2]:.1f}s peak_rss={peak[0]//1024}MB "
          f"per_req={(peak[0]-base)/1024/conc:.0f}MB statuses={sorted(set(r[1] for r in results))}")
    print("sample:", results[0][2])
finally:
    os.killpg(p.pid, 15)
    p.wait()
