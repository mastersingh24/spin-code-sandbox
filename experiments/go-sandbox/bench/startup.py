import os, socket, subprocess, sys, tempfile, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from bench import PROGS, free_port, post, tree_rss_kb

spin = sys.argv[1]
for arg in sys.argv[2:]:
    name, rest = arg.split("=", 1)
    wasm, prefix = rest.rsplit(":", 1)
    lang = name.split("-")[0]
    for run in (1, 2):
        port = free_port()
        d = tempfile.mkdtemp()
        with open(f"{d}/spin.toml", "w") as f:
            f.write(f'spin_manifest_version = 2\n[application]\nname="s"\nversion="0.0.1"\n'
                    f'[[trigger.http]]\nroute="/{prefix}/..."\ncomponent="sb"\n'
                    f'[component.sb]\nsource="{wasm}"\nkey_value_stores=["default"]\n')
        t0 = time.perf_counter()
        p = subprocess.Popen([spin, "up", "-f", f"{d}/spin.toml", "--listen", f"127.0.0.1:{port}"],
                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, cwd=d, start_new_session=True)
        while True:
            try:
                socket.create_connection(("127.0.0.1", port), 0.2).close()
                break
            except OSError:
                time.sleep(0.02)
        st = time.perf_counter() - t0
        time.sleep(2)
        idle = tree_rss_kb(p.pid) // 1024
        dt, _, _ = post(f"http://127.0.0.1:{port}/{prefix}/run", PROGS["hello"][lang])
        after = tree_rss_kb(p.pid) // 1024
        print(f"{name} run{run}: startup={st:.2f}s idle_rss={idle}MB first_req={dt*1000:.0f}ms "
              f"rss_after_1req={after}MB", flush=True)
        os.killpg(p.pid, 15)
        p.wait()
