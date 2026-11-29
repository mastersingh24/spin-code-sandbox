"""Send each given Go file to a fresh Spin Go sandbox and print the raw response.

Usage: one.py <spin> <wasm> <file.go>...
"""
import os, socket, subprocess, sys, tempfile, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from bench import free_port, post

spin, wasm = sys.argv[1:3]
port = free_port()
d = tempfile.mkdtemp()
with open(f"{d}/spin.toml", "w") as f:
    f.write(f'spin_manifest_version = 2\n[application]\nname="o"\nversion="0.0.1"\n'
            f'[[trigger.http]]\nroute="/go/..."\ncomponent="sb"\n'
            f'[component.sb]\nsource="{wasm}"\nkey_value_stores=["default"]\n')
p = subprocess.Popen([spin, "up", "-f", f"{d}/spin.toml", "--listen", f"127.0.0.1:{port}"],
                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, cwd=d, start_new_session=True)
try:
    while True:
        try:
            socket.create_connection(("127.0.0.1", port), 0.2).close()
            break
        except OSError:
            time.sleep(0.05)
    for path in sys.argv[3:]:
        print("==", os.path.basename(path))
        print(post(f"http://127.0.0.1:{port}/go/run", open(path).read())[2].decode())
finally:
    os.killpg(p.pid, 15)
    p.wait()
