#!/usr/bin/env python3
"""mergedata.py IN OUT [MAXGAP]: merge active memory-0 data segments
(i32.const offsets) whose gap is <= MAXGAP bytes, zero-filling the gaps, and
fix the datacount section. Spike-quality tooling."""
import sys

def uleb(b, i):
    r = s = 0
    while True:
        x = b[i]; i += 1
        r |= (x & 0x7F) << s; s += 7
        if not x & 0x80:
            return r, i

def sleb(b, i):
    r = s = 0
    while True:
        x = b[i]; i += 1
        r |= (x & 0x7F) << s; s += 7
        if not x & 0x80:
            if x & 0x40:
                r -= 1 << s
            return r, i

def enc_u(n):
    out = bytearray()
    while True:
        x = n & 0x7F; n >>= 7
        if n:
            out.append(x | 0x80)
        else:
            out.append(x); return bytes(out)

def enc_s(n):
    out = bytearray()
    while True:
        x = n & 0x7F; n >>= 7
        if (n == 0 and not x & 0x40) or (n == -1 and x & 0x40):
            out.append(x); return bytes(out)
        out.append(x | 0x80)

src, dst = sys.argv[1], sys.argv[2]
maxgap = int(sys.argv[3]) if len(sys.argv) > 3 else 4096
drop_passive = len(sys.argv) > 4 and sys.argv[4] == "drop-passive"
b = open(src, "rb").read()
assert b[:8] == b"\0asm\1\0\0\0"
i, secs = 8, []
while i < len(b):
    sid = b[i]; size, j = uleb(b, i + 1)
    secs.append((sid, b[j:j + size])); i = j + size

out = [b[:8]]
nseg = None
for sid, body in secs:
    if sid == 11:
        n, k = uleb(body, 0)
        segs, passive = [], []
        for _ in range(n):
            flag, k = uleb(body, k)
            if flag == 1:
                # Passive segments are referenced by index: they must all come
                # first so that their indices survive the merge.
                assert not segs, "passive segment after an active one"
                ln, k = uleb(body, k)
                passive.append(bytes(body[k:k + ln])); k += ln
                continue
            assert flag == 0, flag
            assert body[k] == 0x41; off, k = sleb(body, k + 1)
            assert body[k] == 0x0B; k += 1
            ln, k = uleb(body, k)
            segs.append([off, bytearray(body[k:k + ln])]); k += ln
        segs.sort(key=lambda s: s[0])
        merged = []
        for off, data in segs:
            if merged and off - (merged[-1][0] + len(merged[-1][1])) <= maxgap:
                last = merged[-1]
                gap = off - (last[0] + len(last[1]))
                assert gap >= 0
                last[1] += bytes(gap) + data
            else:
                merged.append([off, data])
        if drop_passive:
            passive = []
        nseg = len(passive) + len(merged)
        nb = bytearray(enc_u(nseg))
        for data in passive:
            nb += b"\x01" + enc_u(len(data)) + data
        for off, data in merged:
            nb += b"\0\x41" + enc_s(off) + b"\x0b" + enc_u(len(data)) + data
        body = bytes(nb)
        print(f"segments {n} -> {nseg}", file=sys.stderr)
    out.append(bytes([sid]) + enc_u(len(body)) + body)
if nseg is not None:
    for idx, chunk in enumerate(out):
        if idx and chunk[0] == 12:
            out[idx] = b"\x0c" + enc_u(len(enc_u(nseg))) + enc_u(nseg)
open(dst, "wb").write(b"".join(out))
