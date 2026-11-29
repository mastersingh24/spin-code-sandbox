"""Differential test: run each Go file natively (oracle) and through the Spin Go sandbox.

Usage: difftest.py <spin> <go-sandbox.wasm> <corpus-dir>
Pass = same stdout, and same success/failure (exit 0 <-> error null).
"""
import glob, json, os, socket, subprocess, sys, tempfile, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from bench import free_port, post

spin, wasm, corpus = sys.argv[1:4]
GO = ["/home/user/sdk/go1.26.3/bin/go"]
env = dict(os.environ, GOTOOLCHAIN="go1.27.4", GOFLAGS="-mod=mod")

port = free_port()
d = tempfile.mkdtemp()
with open(f"{d}/spin.toml", "w") as f:
    f.write(f'spin_manifest_version = 2\n[application]\nname="d"\nversion="0.0.1"\n'
            f'[[trigger.http]]\nroute="/go/..."\ncomponent="sb"\n'
            f'[component.sb]\nsource="{wasm}"\nkey_value_stores=["default"]\n'
            f'allowed_outbound_hosts=["https://*:*","http://*:*"]\n')
p = subprocess.Popen([spin, "up", "-f", f"{d}/spin.toml", "--listen", f"127.0.0.1:{port}",
                      "--max-instance-memory", "536870912"],
                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, cwd=d, start_new_session=True)
results = []
try:
    while True:
        try:
            socket.create_connection(("127.0.0.1", port), 0.2).close()
            break
        except OSError:
            time.sleep(0.05)
    url = f"http://127.0.0.1:{port}/go/run"
    for path in sorted(glob.glob(os.path.join(corpus, "*.go"))):
        name = os.path.basename(path)
        work = tempfile.mkdtemp()
        native = subprocess.run(GO + ["run", path], capture_output=True, text=True, env=env, cwd=work, timeout=300)
        code = open(path).read()
        dt, st, out = post(url, code, "difftest")
        try:
            body = json.loads(out)
        except ValueError:
            body = {"raw": out[:200].decode(errors="replace")}
        s_stdout = body.get("stdout", "")
        s_ok = st == 200 and body.get("error") is None
        n_ok = native.returncode == 0
        same_out = s_stdout == native.stdout
        verdict = "PASS" if (same_out and s_ok == n_ok) else "FAIL"
        reason = ""
        if verdict == "FAIL":
            if st != 200:
                reason = f"http {st}: {json.dumps(body)[:200]}"
            elif s_ok != n_ok:
                reason = f"native exit={native.returncode}, sandbox error={str(body.get('error'))[:150]!r}"
            else:
                for i, (a, b) in enumerate(zip(native.stdout.splitlines(), s_stdout.splitlines())):
                    if a != b:
                        reason = f"line {i+1}: native={a[:80]!r} sandbox={b[:80]!r}"
                        break
                else:
                    reason = f"line count native={len(native.stdout.splitlines())} sandbox={len(s_stdout.splitlines())}"
        results.append((name, verdict, round(dt * 1000), reason))
        print(f"{verdict} {name:32s} {round(dt*1000):6d} ms {reason}", flush=True)
finally:
    os.killpg(p.pid, 15)
    p.wait()
n = sum(1 for r in results if r[1] == "PASS")
print(f"\n{n}/{len(results)} PASS")
