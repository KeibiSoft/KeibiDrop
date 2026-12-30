"""Teleport rounds between two machines: the MAKER makes and edits files in its mount, the
READER reads them through its own mount. Every round checks sha256 on both sides and takes a
byte census of what the reader fetched, from the reader's kd debug log. Either side is this
machine (an empty command) or a command prefix that runs one shell command there.

  rounds.py --maker "ssh -o BatchMode=yes user@HOST" --maker-mount /home/user/kd/mnt \\
            --maker-r3 /home/user/kd/r3.py --reader-mount ~/kd/mount --reader-log ~/kd/kd.log
  rounds.py --maker "" --maker-mount ~/kd/mount --maker-r3 ~/r3.py \\
            --reader "kdlink sh" --reader-mount /path/on/reader --reader-log /path/on/reader/kd.log

Rounds (default all): cold (a cold copy), seek (96 MiB from the middle of 256 MiB),
edit (one 1 MiB region of a cached file), scattered (eight 64 KiB regions), append (1 MiB),
dirty (the reader writes 4 KiB into a partly cached file, and its fill completes the file).
"""
import argparse
import base64
import json
import os
import shlex
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
MiB = 2 ** 20
CENSUS_SRC = open(os.path.join(HERE, "census.py")).read().split('if __name__ == "__main__":')[0]

SNIPPETS = {
    # sha256 of a range (n = 0: to EOF), and how long the read took.
    "read": """
import hashlib, sys, time
p, off, n = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
t = time.time(); h = hashlib.sha256()
with open(p, 'rb') as f:
    f.seek(off); left = n if n > 0 else None
    while True:
        b = f.read(1 << 20 if left is None else min(1 << 20, left))
        if not b: break
        h.update(b)
        if left is not None:
            left -= len(b)
            if left == 0: break
print('%.3f %s' % (time.time() - t, h.hexdigest()[:16]))
""",
    "size": "import os, sys\nprint(os.path.getsize(sys.argv[1]) if os.path.exists(sys.argv[1]) else -1)",
    "lines": "import sys\nprint(sum(1 for _ in open(sys.argv[1], errors='replace')))",
    "listed": "import os, sys\nd, n = os.path.split(sys.argv[1])\nprint(1 if n in os.listdir(d or '.') else 0)",
    "grep": """
import sys
lines = open(sys.argv[1], errors='replace').readlines()[int(sys.argv[2]):]
print(sum(1 for l in lines if all(w in l for w in sys.argv[3:])))
""",
    "write4k": "import os, sys\nfd = os.open(sys.argv[1], os.O_WRONLY); os.pwrite(fd, b'K' * 4096, 0); os.close(fd)\nprint('ok')",
    "census": CENSUS_SRC + """
import json
lines = open(sys.argv[1], errors='replace').readlines()[int(sys.argv[2]):]
lanes, calls, moved, times = census(lines, sys.argv[3])
twice = sum(len(v) - 1 for v in moved.values() if len(v) > 1) * CHUNK
print(json.dumps({"fetched": sum(lanes.values()), "twice": twice,
                  "report": report(lanes, calls, moved, times, sys.argv[3], int(sys.argv[4]))}))
""",
}


class Side:
    """One machine: this one (prefix "") or the one a command prefix reaches."""

    def __init__(self, prefix, mount, python, r3=None, log=None):
        self.prefix = shlex.split(prefix) if prefix else []
        self.mount, self.python, self.r3, self.log = mount, python, r3, log

    def run(self, cmd, timeout=600):
        argv = self.prefix + [cmd] if self.prefix else ["bash", "-c", cmd]
        r = subprocess.run(argv, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=timeout)
        return r.stdout.strip()

    def py(self, name, *args):
        code = base64.b64encode(SNIPPETS[name].encode()).decode()
        out = self.run(f'{self.python} -I -c "import base64;exec(base64.b64decode(\'{code}\'))" '
                       + " ".join(shlex.quote(str(a)) for a in args))
        return out.splitlines()[-1] if out else ""

    def path(self, name):
        return f"{self.mount}/{name}"

    def r3run(self, *args):
        return self.run(" ".join([self.python, "-I", shlex.quote(self.r3)] + [shlex.quote(str(x)) for x in args]))


class Rounds:
    def __init__(self, a):
        self.a = a
        self.maker = Side(a.maker, a.maker_mount, a.maker_python, r3=a.maker_r3)
        self.reader = Side(a.reader, a.reader_mount, a.reader_python, log=a.reader_log)
        self.results = []

    def wait_for(self, cond, what, timeout=90):
        end = time.time() + timeout
        while time.time() < end:
            if cond():
                return
            time.sleep(0.3)
        raise TimeoutError(what)

    def mark(self):
        return int(self.reader.py("lines", self.reader.log))

    def make(self, name, mib, seed):
        # Wait for the announce before the reader looks the name up: FSKit
        # caches a failed lookup, so a name stat'ed before its announce stays
        # invisible. The "lookup" round records that case on purpose.
        mark = self.mark()
        self.maker.r3run("make", self.maker.path(name), mib, seed)
        self.wait_announce(name, mark)
        self.wait_for(lambda: self.reader.py("size", self.reader.path(name)) == str(mib * MiB),
                      f"{name} announced to the reader with {mib} MiB")

    def lookup(self):
        """The reader looks a name up BEFORE the file arrives. macFUSE then
        shows it; FSKit on macOS 27.0.1 keeps it not found by name while a listing shows
        it. Recorded as LIMIT, not counted as a data failure."""
        n = self.name("lookup")
        if self.reader.py("size", self.reader.path(n)) != "-1":
            raise RuntimeError(f"{n} exists on the reader before the round")
        mark = self.mark()
        self.maker.r3run("make", self.maker.path(n), 8, self.a.seed + 6)
        self.wait_announce(n, mark)
        listed = self.reader.py("listed", self.reader.path(n)) == "1"
        try:
            self.wait_for(lambda: self.reader.py("size", self.reader.path(n)) == str(8 * MiB),
                          f"{n} visible by name", timeout=30)
        except TimeoutError:
            self.results.append(("lookup", 0.0, 0.0, f"not found by name after 30 s, listed {listed}", "LIMIT"))
            print(f"lookup    LIMIT: {n} not found by name after 30 s; listed: {listed}", flush=True)
            return
        dt, h = self.read(n)
        self.record("lookup", n, 8 * MiB, mark, f"visible by name, listed {listed}", h,
                    self.maker.py("read", self.maker.path(n), 0, 0).split()[1])

    def wait_announce(self, name, mark):
        self.wait_for(lambda: int(self.reader.py("grep", self.reader.log, mark, "req-type=ADD_FILE", f"path=/{name}")) > 0,
                      f"the edit of {name} announced to the reader")
        time.sleep(self.a.settle)

    def read(self, name, off=0, n=0):
        dt, h = self.reader.py("read", self.reader.path(name), off, n).split()
        return float(dt), h

    def record(self, rnd, name, size, mark, note, reader_sha, maker_sha):
        c = json.loads(self.reader.py("census", self.reader.log, mark, "/" + name, size))
        ok = "EQUAL" if reader_sha == maker_sha else "DIFFERENT"
        self.results.append((rnd, c["fetched"] / MiB, c["twice"] / MiB, note, ok))
        print(f"{rnd:9s} fetched {c['fetched'] / MiB:7.1f} MiB  twice {c['twice'] / MiB:5.1f} MiB  {note}  sha256 {ok}")
        print("   " + c["report"].replace("\n", "\n   "), flush=True)

    def name(self, rnd):
        return f"rd-{rnd}-{self.a.seed}.bin"

    def cold(self):
        n = self.name("cold"); mark = self.mark()
        self.make(n, 128, self.a.seed)
        dt, h = self.read(n)
        self.record("cold", n, 128 * MiB, mark, f"{128 / dt:5.1f} MiB/s", h, self.maker.py("read", self.maker.path(n), 0, 0).split()[1])

    def seek(self):
        n = self.name("seek"); mark = self.mark()
        self.make(n, 256, self.a.seed + 1)
        dt, h = self.read(n, 128 * MiB, 96 * MiB)
        self.record("seek", n, 256 * MiB, mark, f"{96 / dt:5.1f} MiB/s", h,
                    self.maker.py("read", self.maker.path(n), 128 * MiB, 96 * MiB).split()[1])

    def edited(self, rnd, seed, edit):
        n = self.name(rnd)
        self.make(n, 128, seed)
        self.read(n)  # the reader caches the whole file
        mark = self.mark()
        edit(self.maker.path(n))
        self.wait_announce(n, mark)
        dt, h = self.read(n)
        self.record(rnd, n, 128 * MiB, mark, f"read {dt:4.1f} s", h, self.maker.py("read", self.maker.path(n), 0, 0).split()[1])

    def edit(self):
        self.edited("edit", self.a.seed + 2, lambda p: self.maker.r3run("edit", p, self.a.seed + 102, 1, MiB))

    def scattered(self):
        self.edited("scattered", self.a.seed + 3, lambda p: self.maker.r3run("edit", p, self.a.seed + 103, 8, 64 * 1024))

    def append(self):
        self.edited("append", self.a.seed + 4, lambda p: self.maker.r3run("append", p, 1, self.a.seed + 104))

    def dirty(self):
        # The reader writes 4 KiB without reading the region the maker changed,
        # so the owner keeps a conflict copy (the blind-overwrite rule).
        # Expected.
        n = self.name("dirty")
        self.make(n, 128, self.a.seed + 5)
        self.read(n)  # cache the whole file, then the maker edits its middle
        mark = self.mark()
        self.maker.r3run("edit", self.maker.path(n), self.a.seed + 105, 1, MiB)
        self.wait_announce(n, mark)
        mark = self.mark()
        self.reader.py("write4k", self.reader.path(n))
        fills = lambda: int(self.reader.py("grep", self.reader.log, mark, "fill message", f"prefetch=/{n} "))
        self.wait_for(lambda: fills() > 0, f"a fill of {n}")
        while True:
            k = fills(); time.sleep(3)
            if fills() == k:
                break
        time.sleep(self.a.settle + 3)  # the announce of the reader's edit reaches the maker
        self.record("dirty", n, 128 * MiB, mark, "fill after a 4 KiB write", self.read(n)[1],
                    self.maker.py("read", self.maker.path(n), 0, 0).split()[1])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--maker", default="", help='command prefix for the maker; "" = this machine')
    ap.add_argument("--maker-mount", required=True)
    ap.add_argument("--maker-r3", required=True)
    ap.add_argument("--maker-python", default="python3")
    ap.add_argument("--reader", default="", help='command prefix for the reader; "" = this machine')
    ap.add_argument("--reader-mount", required=True)
    ap.add_argument("--reader-log", required=True)
    ap.add_argument("--reader-python", default="python3")
    ap.add_argument("--rounds", default="cold,seek,edit,scattered,append,dirty")
    ap.add_argument("--seed", type=int, default=int(time.time()) % 100000)
    ap.add_argument("--settle", type=float, default=3.0, help="seconds after an announce")
    a = ap.parse_args()
    for k in ("maker_mount", "reader_mount", "reader_log", "maker_r3"):
        v = getattr(a, k)
        if v.startswith("~") and not (a.maker if k.startswith("maker") else a.reader):
            setattr(a, k, os.path.expanduser(v))
    r = Rounds(a)
    for rnd in a.rounds.split(","):
        getattr(r, rnd)()
    print("\n| round | fetched MiB | moved twice MiB | rate or note | sha256 |\n|---|---|---|---|---|")
    for rnd, f, t, note, ok in r.results:
        print(f"| {rnd} | {f:.1f} | {t:.1f} | {note.strip()} | {ok} |")
    # LIMIT is a known platform limitation that a round records, not a data
    # failure.
    sys.exit(0 if all(x[4] in ("EQUAL", "LIMIT") for x in r.results) else 1)


if __name__ == "__main__":
    main()
