"""A SQLite database in WAL mode on the mount: a writer and a second reader
connection, in a child process so a SIGBUS shows as an exit code.
usage: waltest.py <directory on the mount>"""
import subprocess
import sys

child = r'''
import os, sqlite3, sys
d = sys.argv[1]
os.makedirs(d, exist_ok=True)
p = os.path.join(d, "ledger.db")
for suffix in ("", "-wal", "-shm"):
    try: os.remove(p + suffix)
    except FileNotFoundError: pass
w = sqlite3.connect(p, isolation_level=None)
print("journal_mode", w.execute("pragma journal_mode=wal").fetchone()[0])
w.execute("create table entry (id integer primary key, amount integer)")
r = sqlite3.connect(p, isolation_level=None)
for t in range(50):
    w.execute("begin")
    for i in range(20):
        w.execute("insert into entry (amount) values (?)", (100 if i % 2 else -100,))
    w.execute("commit")
    n, s = r.execute("select count(*), coalesce(sum(amount), 0) from entry").fetchone()
    assert n == (t + 1) * 20 and s == 0, (n, s)
print("rows", n, "balance", s, "integrity", w.execute("pragma integrity_check").fetchone()[0])
print("checkpoint", w.execute("pragma wal_checkpoint(truncate)").fetchone())
w.close(); r.close()
print("files", sorted(f for f in os.listdir(d) if f.startswith("ledger.db")))
'''
r = subprocess.run([sys.executable, "-I", "-c", child, sys.argv[1]], capture_output=True, text=True)
print("child exit", r.returncode)
print(r.stdout.strip())
if r.stderr.strip():
    print("stderr:", r.stderr.strip().splitlines()[-1][:200])
