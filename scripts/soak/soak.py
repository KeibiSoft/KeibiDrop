#!/usr/bin/env python3
# soak.py: a seeded convergence soak for Teleport. Each side owns <root>/<side>/
# and both edit <root>/shared/; every write logs the hash it saw before and the
# hash it left, so check tells a legitimate overwrite from a lost write.
#
#   soak.py run      --root <mount>/soak --side A|B --seed N --ops N [--pause-ms LO,HI] --log <ndjson>
#   soak.py manifest --root <mount>/soak > manifest.txt
#   soak.py check    --ma manA --mb manB --la logA --lb logB
import argparse, csv, hashlib, io, json, math, os, random, shutil, sqlite3, struct, subprocess, sys, time, wave, zipfile, zlib
from collections import Counter

def rel(path, root):
    # Logs and manifests name files with '/' on every OS, so a Windows side's lines match a Mac's.
    return os.path.relpath(path, root).replace(os.sep, "/")

def sha(path):
    h = hashlib.sha256()
    try:
        with open(path, "rb") as f:
            for b in iter(lambda: f.read(1 << 20), b""):
                h.update(b)
    except FileNotFoundError:
        return ""
    return h.hexdigest()

def atomic_write(path, data, tag):
    # The editor save: write a hidden temp file next to the target, then rename it over.
    tmp = os.path.join(os.path.dirname(path), ".%s.tmp-%s" % (os.path.basename(path), tag))
    with open(tmp, "wb") as f:
        f.write(data)
        f.flush(); os.fsync(f.fileno())
    os.replace(tmp, path)

# ---- format makers and editors (pure where possible: bytes in, bytes out) ----
def make_text(r, n): return "".join("%06d %s\n" % (i, "".join(r.choice("abcdefghij ") for _ in range(r.randint(20, 90)))) for i in range(n)).encode()
def make_json(r): return json.dumps({"id": r.randint(1, 1 << 30), "tags": [r.choice("abcxyz") for _ in range(5)], "n": r.random()}, indent=2).encode()
def edit_json(r, b):
    try: d = json.loads(b or b"{}")
    except ValueError: d = {}
    d["k%d" % r.randint(0, 20)] = r.randint(0, 1 << 20); d["edited"] = time.time()
    return json.dumps(d, indent=2, sort_keys=True).encode()
def make_code(r):
    return ("def f%d(x):\n    return x * %d + %d\n\nif __name__ == '__main__':\n    print(f%d(3))\n" % ((r.randint(0, 99),) * 1 + (r.randint(1, 9), r.randint(0, 99), 0))).encode()
def edit_code(r, b):
    lines = (b or b"").decode(errors="replace").splitlines() or ["pass"]
    i = r.randrange(len(lines)); lines.insert(i, "# edit %d %d" % (r.randint(0, 1 << 20), int(time.time() * 1000)))
    return ("\n".join(lines) + "\n").encode()
def make_wav(r, secs=2.0, rate=22050):
    buf = io.BytesIO(); f = r.randint(200, 900)
    with wave.open(buf, "wb") as w:
        w.setnchannels(1); w.setsampwidth(2); w.setframerate(rate)
        w.writeframes(b"".join(struct.pack("<h", int(12000 * math.sin(2 * math.pi * f * i / rate))) for i in range(int(secs * rate))))
    return buf.getvalue()
def edit_wav(r, b):
    # Audacity-style: cut a segment, insert silence, or change the gain; then save the whole file.
    try:
        with wave.open(io.BytesIO(b), "rb") as w:
            p = w.getparams(); frames = bytearray(w.readframes(w.getnframes()))
    except Exception:
        return make_wav(r)
    n = len(frames) // 2; a = r.randrange(max(1, n)); z = min(n, a + r.randint(100, 4000)); op = r.choice(["cut", "silence", "gain"])
    if op == "cut": del frames[a * 2:z * 2]
    elif op == "silence": frames[a * 2:a * 2] = b"\0\0" * r.randint(100, 4000)
    else:
        for i in range(a, z):
            v = struct.unpack_from("<h", frames, i * 2)[0]; struct.pack_into("<h", frames, i * 2, max(-32768, min(32767, int(v * 0.5))))
    out = io.BytesIO()
    with wave.open(out, "wb") as w:
        w.setparams(p); w.writeframes(bytes(frames))
    return out.getvalue()
def make_png(r, w=64, h=48):
    raw = b"".join(b"\0" + bytes(r.randrange(256) for _ in range(w * 3)) for _ in range(h))
    def chunk(t, d): return struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xffffffff)
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0)) + chunk(b"IDAT", zlib.compress(raw)) + chunk(b"IEND", b"")
def make_zip(r, b=None):
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
        z.writestr("word/document.xml", "<doc>%s</doc>" % "".join(r.choice("lorem ipsum ") for _ in range(r.randint(200, 2000))))
        z.writestr("docProps/core.xml", "<edited>%f</edited>" % time.time())
    return out.getvalue()

def make_pdf(r):
    # A minimal valid one-page PDF. Real editors also append incremental updates (pdf_incremental).
    body = "BT /F1 12 Tf 72 720 Td (soak %d) Tj ET" % r.randint(0, 1 << 30)
    objs = ["<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
            "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
            "<< /Length %d >>\nstream\n%s\nendstream" % (len(body), body), "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"]
    out, offs = io.BytesIO(), []
    out.write(b"%PDF-1.4\n")
    for i, o in enumerate(objs, 1):
        offs.append(out.tell()); out.write(("%d 0 obj\n%s\nendobj\n" % (i, o)).encode())
    x = out.tell(); out.write(("xref\n0 %d\n0000000000 65535 f \n" % (len(objs) + 1)).encode())
    for o in offs: out.write(("%010d 00000 n \n" % o).encode())
    out.write(("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n" % (len(objs) + 1, x)).encode())
    return out.getvalue()
def make_tgz(r):
    import tarfile
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w:gz") as t:
        for i in range(r.randint(2, 6)):
            d = make_text(r, r.randint(5, 80)); ti = tarfile.TarInfo("doc-%d.txt" % i); ti.size = len(d); ti.mtime = int(time.time()); t.addfile(ti, io.BytesIO(d))
    return out.getvalue()
def make_xlsx(r):
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
        z.writestr("[Content_Types].xml", "<Types/>")
        z.writestr("xl/worksheets/sheet1.xml", "<sheetData>%s</sheetData>" % "".join("<row r='%d'><c><v>%d</v></c></row>" % (i, r.randint(0, 1 << 20)) for i in range(r.randint(10, 300))))
    return out.getvalue()
def make_numbers(r):
    # Apple Numbers saves a package as a zip of protobuf .iwa streams; this mirrors that shape.
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w", zipfile.ZIP_STORED) as z:
        z.writestr("Index/Document.iwa", os.urandom(r.randint(2000, 40000))); z.writestr("Metadata/Properties.plist", "<plist>%f</plist>" % time.time())
    return out.getvalue()
def ledger_txn(path, r, wal):
    # Double-entry ledger: every transaction posts +x and -x, so the sum is 0 in every consistent state.
    c = sqlite3.connect(path); c.execute("pragma journal_mode=%s" % ("wal" if wal else "delete"))
    c.execute("create table if not exists entries(id integer primary key, txn integer, account text, amount integer)")
    with c:
        for _ in range(r.randint(1, 20)):
            t, x = r.randint(0, 1 << 30), r.randint(1, 100000); a, b = r.sample(["cash", "bank", "sales", "rent", "vat"], 2)
            c.execute("insert into entries(txn, account, amount) values(?,?,?)", (t, a, x)); c.execute("insert into entries(txn, account, amount) values(?,?,?)", (t, b, -x))
    c.close()
def dbcheck(root):
    res = []
    for dp, dn, fn in os.walk(root):
        for n in sorted(fn):
            if not (n.endswith(".sqlite") or n.endswith(".ledger") or n.endswith(".ledgerwal")): continue
            if n.endswith(".ledgerwal") and os.environ.get("SOAK_SKIP_WAL"): continue  # WAL on a FUSE mount can SIGBUS the reader
            p = os.path.join(dp, n)
            try:
                # A WAL database closed cleanly has no -wal file, and read-only SQLite cannot make
                # one: "unable to open database file" (2026-12-13, 3 of 20 here, the same on local
                # disk). With no -wal there is nothing uncommitted, so immutable reads it exactly.
                uri = "file:%s?mode=ro" % p
                if n.endswith(".ledgerwal") and not os.path.exists(p + "-wal"):
                    uri += "&immutable=1"
                c = sqlite3.connect(uri, uri=True); ic = c.execute("pragma integrity_check").fetchone()[0]
                bal = c.execute("select coalesce(sum(amount),0), count(*) from entries").fetchone() if "ledger" in n else None
                c.close(); res.append({"file": rel(p, root), "integrity": ic, "balance_rows": bal})
            except Exception as e:
                res.append({"file": rel(p, root), "error": repr(e)[:200]})
    return res

class Side:
    def __init__(s, root, side, seed, log, mix="soak"):
        s.root, s.side, s.r = root, side, random.Random(seed)
        s.own = os.path.join(root, side); s.shared = os.path.join(root, "shared")
        os.makedirs(s.own, exist_ok=True); os.makedirs(s.shared, exist_ok=True)
        s.log = open(log, "a"); s.n = 0
        s.stress = mix == "stress"
        s.bigs = big_files(os.path.join(s.own, "tree")) if s.stress else []  # in-place media edits: own files only
    def record(s, op, path, base, ok=True, note="", **extra):
        rec = {"t": time.time(), "side": s.side, "op": op, "path": rel(path, s.root),
               "base": base, "sha": sha(path) if os.path.isfile(path) else "", "ok": ok, "note": note}
        rec.update(extra)
        s.log.write(json.dumps(rec) + "\n"); s.log.flush()
    def pick(s, d, ext):
        names = [n for n in os.listdir(d) if n.endswith(ext) and not n.startswith(".")] if os.path.isdir(d) else []
        return os.path.join(d, s.r.choice(names)) if names and s.r.random() < 0.8 else os.path.join(d, "%s-%d%s" % (s.side, s.r.randint(0, 9), ext))
    def write(s, op, path, data):
        base = sha(path); atomic_write(path, data, "%s%d" % (s.side, s.n)); s.record(op, path, base)
    def step(s):
        s.n += 1; r = s.r; d = s.shared if r.random() < 0.3 else s.own
        op = r.choice(["text_append", "text_save", "json", "csv", "code", "sqlite", "zip", "wav", "png", "bin_region", "bin_truncate", "rename", "delete", "mkdir", "mp4",
                       "pdf", "pdf_incremental", "tgz", "xlsx", "numbers", "ledger", "ledger_wal"] + (STRESS_OPS * 2 if s.stress else []))
        try:
            if op in STRESS_OPS:
                stress_step(s, op); return
            if op == "pdf": p = s.pick(d, ".pdf"); s.write(op, p, make_pdf(r)); return
            if op == "pdf_incremental":
                p = s.pick(d, ".pdf")
                if os.path.exists(p):
                    base = sha(p)
                    with open(p, "ab") as f:  # an incremental save appends an update section in place
                        f.write(("6 0 obj\n<< /Annot %d >>\nendobj\n%%%%EOF\n" % r.randint(0, 1 << 30)).encode()); f.flush(); os.fsync(f.fileno())
                    s.record(op, p, base)
                return
            if op == "tgz": p = s.pick(d, ".tar.gz"); s.write(op, p, make_tgz(r)); return
            if op == "xlsx": p = s.pick(d, ".xlsx"); s.write(op, p, make_xlsx(r)); return
            if op == "numbers": p = s.pick(d, ".numbers"); s.write(op, p, make_numbers(r)); return
            if op in ("ledger", "ledger_wal"):
                p = s.pick(s.own, ".ledgerwal" if op == "ledger_wal" else ".ledger"); base = sha(p)  # single writer per database
                if op == "ledger_wal":  # WAL on a FUSE mount can kill the writer (SIGBUS); run it in a child process
                    code = "import random,sys; sys.path.insert(0, %r); import soak; soak.ledger_txn(%r, random.Random(%d), True)" % (os.path.dirname(os.path.abspath(__file__)), p, r.randint(0, 1 << 30))
                    rc = subprocess.run([sys.executable, "-I", "-c", code], timeout=120).returncode
                    if rc != 0:
                        s.log.write(json.dumps({"t": time.time(), "side": s.side, "op": op, "path": rel(p, s.root), "error": "child exit %d (SIGBUS is 138 via the shell, -10 here)" % rc}) + "\n"); s.log.flush(); return
                else:
                    ledger_txn(p, r, False)
                s.record(op, p, base); return
            if op == "text_append":
                p = s.pick(d, ".log"); base = sha(p)
                with open(p, "ab") as f: f.write(make_text(r, r.randint(1, 20))); f.flush(); os.fsync(f.fileno())
                s.record(op, p, base)
            elif op == "text_save": p = s.pick(d, ".md"); s.write(op, p, make_text(r, r.randint(5, 200)))
            elif op == "json": p = s.pick(d, ".json"); s.write(op, p, edit_json(r, open(p, "rb").read() if os.path.exists(p) else b""))
            elif op == "csv":
                p = s.pick(d, ".csv"); base = sha(p)
                with open(p, "a", newline="") as f: csv.writer(f).writerows([[r.randint(0, 1 << 20), r.random(), s.side] for _ in range(r.randint(1, 30))])
                s.record(op, p, base)
            elif op == "code": p = s.pick(d, ".py"); s.write(op, p, edit_code(r, open(p, "rb").read() if os.path.exists(p) else make_code(r)))
            elif op == "sqlite":
                p = s.pick(s.own, ".sqlite"); base = sha(p)   # single writer per database: SQLite locks do not cross machines
                c = sqlite3.connect(p); c.execute("create table if not exists t(k integer primary key, v text)")
                c.executemany("insert or replace into t values(?,?)", [(r.randint(0, 5000), "v%d" % r.randint(0, 1 << 20)) for _ in range(r.randint(1, 200))])
                c.commit(); c.close(); s.record(op, p, base)
            elif op == "zip": p = s.pick(d, ".docx"); s.write(op, p, make_zip(r))
            elif op == "wav": p = s.pick(s.own, ".wav"); s.write(op, p, edit_wav(r, open(p, "rb").read()) if os.path.exists(p) else make_wav(r))
            elif op == "png": p = s.pick(s.own, ".png"); s.write(op, p, make_png(r))
            elif op == "bin_region":
                p = s.pick(d, ".bin"); base = sha(p)
                if not os.path.exists(p): open(p, "wb").write(os.urandom(r.randint(1, 4) << 20))
                size = os.path.getsize(p)
                off, n = r.randrange(max(1, size)), r.randint(1, 65536)
                with open(p, "r+b") as f:
                    f.seek(off); f.write(os.urandom(n)); f.flush(); os.fsync(f.fileno())
                s.record(op, p, base, off=off, len=n, size=max(size, off + n))
            elif op == "bin_truncate":
                p = s.pick(s.own, ".bin")
                if os.path.exists(p):
                    base = sha(p); os.truncate(p, r.randrange(max(1, os.path.getsize(p)))); s.record(op, p, base)
            elif op == "rename":
                names = [n for n in os.listdir(s.own) if not n.startswith(".") and os.path.isfile(os.path.join(s.own, n))]
                if names:
                    a = os.path.join(s.own, r.choice(names)); b = os.path.join(s.own, "ren-%d-%s" % (r.randint(0, 99), os.path.basename(a)))
                    os.replace(a, b); s.record("rename_from", a, sha(b), note=rel(b, s.root)); s.record("rename_to", b, "")
            elif op == "delete":
                names = [n for n in os.listdir(s.own) if not n.startswith(".") and os.path.isfile(os.path.join(s.own, n))]
                if names and r.random() < 0.5:
                    p = os.path.join(s.own, r.choice(names)); base = sha(p); os.remove(p); s.record(op, p, base)
            elif op == "mkdir":
                p = os.path.join(s.own, "dir%d" % r.randint(0, 3), "sub%d" % r.randint(0, 3)); os.makedirs(p, exist_ok=True)
                q = os.path.join(p, "note-%d.txt" % r.randint(0, 9)); s.write("nested_save", q, make_text(r, r.randint(1, 30)))
            elif op == "mp4" and shutil.which("ffmpeg") and r.random() < 0.3:
                p = os.path.join(s.own, "clip-%d.mp4" % r.randint(0, 2)); tmp = p + ".ff.mp4"
                if not os.path.exists(p):
                    cmd = ["ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc=duration=2:size=160x120:rate=15", "-pix_fmt", "yuv420p", tmp]
                else:  # an export: remux with new metadata, the way an editor re-exports a cut
                    cmd = ["ffmpeg", "-loglevel", "error", "-y", "-i", p, "-c", "copy", "-metadata", "title=edit%d" % r.randint(0, 1 << 20), tmp]
                base = sha(p); subprocess.run(cmd, check=True, timeout=60); os.replace(tmp, p); s.record("mp4_export", p, base)
        except Exception as e:
            s.log.write(json.dumps({"t": time.time(), "side": s.side, "op": op, "error": repr(e)[:300]}) + "\n"); s.log.flush()

# ---- stress additions: a big seeded tree, in-place edits of large media, git, latency probes ----
# The stress mix keeps the soak's single-writer rule for databases and repositories: each side
# commits only into its own repo; the friend only reads it (git log, git --no-optional-locks status).

def wav_bytes(secs, rate=22050, ch=1, freq=440):
    # One period repeated: fast for long clips, still a valid PCM WAV.
    period = max(1, rate // freq)
    one = b"".join(struct.pack("<h", int(12000 * math.sin(2 * math.pi * i / period))) * ch for i in range(period))
    frames = one * (int(secs * rate) // period + 1)
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(ch); w.setsampwidth(2); w.setframerate(rate); w.writeframes(frames[:int(secs * rate) * 2 * ch])
    return buf.getvalue()

def big_pdf(r, kib):
    # A valid PDF whose page stream is about kib KiB of text.
    lines = ["(%s) Tj T*" % "".join(r.choice("abcdefghij ") for _ in range(80)) for _ in range(max(1, kib * 1024 // 90))]
    body = "BT /F1 9 Tf 12 TL 36 760 Td %s ET" % " ".join(lines)
    objs = ["<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
            "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
            "<< /Length %d >>\nstream\n%s\nendstream" % (len(body), body), "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"]
    out, offs = io.BytesIO(), []
    out.write(b"%PDF-1.4\n")
    for i, o in enumerate(objs, 1):
        offs.append(out.tell()); out.write(("%d 0 obj\n%s\nendobj\n" % (i, o)).encode())
    x = out.tell(); out.write(("xref\n0 %d\n0000000000 65535 f \n" % (len(objs) + 1)).encode())
    for o in offs: out.write(("%010d 00000 n \n" % o).encode())
    out.write(("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n" % (len(objs) + 1, x)).encode())
    return out.getvalue()

def tool_convert(cmd, src, dst):
    # sips (images) and afconvert (audio) ship with macOS; ffmpeg only where installed.
    try:
        subprocess.run(cmd, check=True, timeout=300, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        return os.path.exists(dst)
    except (OSError, subprocess.SubprocessError):
        return False
    finally:
        if src and os.path.exists(src): os.remove(src)

SEED_KINDS = [  # weight, kind
    (14, "txt"), (8, "md"), (8, "log"), (6, "json"), (5, "csv"), (8, "py"), (5, "pdf"), (3, "docx"), (2, "xlsx"),
    (2, "numbers"), (2, "tgz"), (5, "png"), (3, "jpg"), (1, "heic"), (1, "tiff"), (5, "wav"), (2, "m4a"),
    (1, "caf"), (1, "aiff"), (3, "mp4"), (2, "mov"), (6, "bin")]

def log_uniform(r, lo, hi):
    return int(math.exp(r.uniform(math.log(lo), math.log(hi))))

def seed_file(r, kind, path, budget):
    """Writes one seed file of kind at path and returns its size, or 0 when its tool is missing.
    budget is the bytes still allowed for large files."""
    tmp = path + ".seed-src"
    if kind in ("txt", "md", "log"): data = make_text(r, max(1, log_uniform(r, 60, 512 * 1024) // 60))
    elif kind == "json": data = json.dumps([json.loads(make_json(r)) for _ in range(log_uniform(r, 1, 2000))], indent=1).encode()
    elif kind == "csv": data = "".join("%d,%f,%s\n" % (r.randint(0, 1 << 30), r.random(), r.choice("abc")) for _ in range(log_uniform(r, 1, 20000))).encode()
    elif kind == "py": data = make_code(r) * log_uniform(r, 1, 400)
    elif kind == "pdf": data = big_pdf(r, min(log_uniform(r, 2, 8192), max(2, budget // 1024)))
    elif kind == "docx": data = make_zip(r)
    elif kind == "xlsx": data = make_xlsx(r)
    elif kind == "numbers": data = make_numbers(r)
    elif kind == "tgz": data = make_tgz(r)
    elif kind == "png": side = log_uniform(r, 32, 1400); data = make_png(r, side, max(16, side * 3 // 4))
    elif kind == "wav": data = wav_bytes(min(log_uniform(r, 1, 900), max(1, budget // 88200)), rate=44100, ch=1, freq=r.randint(200, 900))
    elif kind == "bin": data = os.urandom(min(log_uniform(r, 1024, 256 << 20), max(1024, budget)))
    elif kind in ("jpg", "heic", "tiff"):
        side = log_uniform(r, 64, 2400); open(tmp, "wb").write(make_png(r, side, max(16, side * 3 // 4)))
        fmt = {"jpg": "jpeg", "heic": "heic", "tiff": "tiff"}[kind]
        return os.path.getsize(path) if shutil.which("sips") and tool_convert(["sips", "-s", "format", fmt, tmp, "--out", path], tmp, path) else 0
    elif kind in ("m4a", "caf", "aiff"):
        open(tmp, "wb").write(wav_bytes(min(log_uniform(r, 2, 600), max(2, budget // 44100)), rate=44100, freq=r.randint(200, 900)))
        args = {"m4a": ["-f", "m4af", "-d", "aac"], "caf": ["-f", "caff", "-d", "aac"], "aiff": ["-f", "AIFF", "-d", "BEI16"]}[kind]
        return os.path.getsize(path) if shutil.which("afconvert") and tool_convert(["afconvert"] + args + [tmp, path], tmp, path) else 0
    elif kind in ("mp4", "mov"):
        if not shutil.which("ffmpeg"): return 0
        secs = min(log_uniform(r, 2, 120), max(2, budget // (400 * 1024)))
        size = r.choice(["320x240", "640x360", "1280x720"])
        cmd = ["ffmpeg", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc=duration=%d:size=%s:rate=30" % (secs, size),
               "-f", "lavfi", "-i", "sine=frequency=%d:duration=%d" % (r.randint(200, 900), secs),
               "-c:v", "libx264", "-preset", "ultrafast", "-crf", "20", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", path]
        return os.path.getsize(path) if tool_convert(cmd, None, path) else 0
    else: return 0
    atomic_write(path, data, "seed")
    return len(data)

def seed_tree(root, side, seed, files, dirs, budget_mb, log):
    """The seed phase: a tree of files of every kind under <root>/<side>/tree, written through the
    mount, so it is also the big-burst test of the announce batching; plus <side>/repo, a git repo."""
    r = random.Random(seed); out = open(log, "a"); t0 = time.time()
    base = os.path.join(root, side, "tree")
    folders = [os.path.join(base, "d%02d" % (i // 8), "s%d" % (i % 8)) for i in range(dirs)]
    for f in folders: os.makedirs(f, exist_ok=True)
    budget = budget_mb << 20
    weights = [w for w, _ in SEED_KINDS]; kinds = [k for _, k in SEED_KINDS]
    made, total = Counter(), 0
    for i in range(files):
        kind = r.choices(kinds, weights)[0]
        path = os.path.join(r.choice(folders), "%s-%04d.%s" % (kind, i, kind))
        try:
            n = seed_file(r, kind, path, max(0, budget - total))
        except Exception as e:
            out.write(json.dumps({"t": time.time(), "side": side, "op": "seed", "path": rel(path, root), "error": repr(e)[:200]}) + "\n"); continue
        if n == 0: continue
        total += n; made[kind] += 1
        out.write(json.dumps({"t": time.time(), "side": side, "op": "seed", "kind": kind, "path": rel(path, root), "size": n, "sha": sha(path)}) + "\n")
    repo = os.path.join(root, side, "repo")
    os.makedirs(repo, exist_ok=True)
    for i in range(40):
        open(os.path.join(repo, "mod%02d.py" % i), "wb").write(make_code(r) * r.randint(1, 40))
    git(repo, "init", "-q"); git(repo, "add", "-A"); git(repo, "commit", "-q", "-m", "seed %s" % side)
    out.write(json.dumps({"t": time.time(), "side": side, "op": "seed_done", "files": sum(made.values()), "bytes": total,
                          "kinds": dict(made), "secs": round(time.time() - t0, 1)}) + "\n"); out.close()
    return made, total

def git(repo, *args):
    env = dict(os.environ, GIT_AUTHOR_NAME="soak", GIT_AUTHOR_EMAIL="soak@example.invalid",
               GIT_COMMITTER_NAME="soak", GIT_COMMITTER_EMAIL="soak@example.invalid")
    return subprocess.run(["git", "-C", repo] + list(args), check=True, timeout=120, capture_output=True, env=env).stdout.decode(errors="replace")

def big_files(root, min_size=1 << 20):
    out = []
    for dp, dn, fn in os.walk(root):
        dn[:] = [d for d in dn if not d.startswith(".") and d != "repo"]
        for n in fn:
            p = os.path.join(dp, n)
            try:
                if not n.startswith(".") and os.path.getsize(p) >= min_size: out.append(p)
            except OSError: pass
    return out

def stress_step(s, op):
    """One stress op; returns False when it does not apply to this tree. In-place ops record the
    changed region (off, len), so the report can set the friend's fetched bytes against it."""
    r = s.r
    if op.startswith("media_"):
        cands = s.bigs or []
        if not cands: return False
        p = r.choice(cands); size = os.path.getsize(p); base = sha(p)
        if op == "media_meta":  # an atom, tag or EXIF rewrite near the head or the tail
            n = r.randint(4096, 65536); off = r.choice([r.randrange(0, min(size, 1 << 20)), max(0, size - r.randint(n, 1 << 20))])
            with open(p, "r+b") as f: f.seek(off); f.write(os.urandom(n)); f.flush(); os.fsync(f.fileno())
            s.record(op, p, base, off=off, len=n, size=size)
        elif op == "media_append":  # a recording that grows
            n = r.randint(1 << 20, 8 << 20)
            with open(p, "ab") as f: f.write(os.urandom(n)); f.flush(); os.fsync(f.fileno())
            s.record(op, p, base, off=size, len=n, size=size + n)
        elif op == "media_swap":  # an editor's save: the whole file rewritten, one region changed
            data = bytearray(open(p, "rb").read()); n = r.randint(65536, 1 << 20); off = r.randrange(0, max(1, len(data) - n))
            data[off:off + n] = os.urandom(min(n, len(data) - off)); atomic_write(p, bytes(data), "%s%d" % (s.side, s.n))
            s.record(op, p, base, off=off, len=n, size=len(data))
        elif op == "media_trim":
            n = min(8 << 20, size // 4)
            if n <= 0: return False
            os.truncate(p, size - n); s.record(op, p, base, off=size - n, len=0, size=size - n)
        return True
    if op == "git_commit":  # this side's own repo only
        repo = os.path.join(s.root, s.side, "repo")
        if not os.path.isdir(os.path.join(repo, ".git")): return False
        for _ in range(r.randint(1, 5)):
            q = os.path.join(repo, "mod%02d.py" % r.randint(0, 59)); open(q, "ab").write(("# %s %d\n" % (s.side, r.randint(0, 1 << 30))).encode())
        t0 = time.time(); git(repo, "add", "-A"); git(repo, "commit", "-q", "-m", "%s %d" % (s.side, s.n))
        s.record(op, repo, "", note="%.0f ms" % ((time.time() - t0) * 1000)); return True
    if op == "git_read":  # the friend's repo, read-only
        repo = os.path.join(s.root, "B" if s.side == "A" else "A", "repo")
        if not os.path.isdir(os.path.join(repo, ".git")): return False
        t0 = time.time()
        try:
            head = git(repo, "log", "-1", "--format=%h %s").strip(); git(repo, "--no-optional-locks", "status", "--porcelain")
            s.record(op, repo, "", note="%s; %.0f ms" % (head, (time.time() - t0) * 1000))
        except subprocess.CalledProcessError as e:
            s.record(op, repo, "", ok=False, note=(e.stderr or b"").decode(errors="replace")[:200])
        return True
    return False

STRESS_OPS = ["media_meta", "media_append", "media_swap", "media_trim", "git_commit", "git_read"]

# Latency probes: the prober changes a file, the echo on the other side acks,
# and the prober times the round trip, with no clock sync. Probes live in a
# subfolder, as FSKit keeps a failed lookup in the top folder.
PROBE_KINDS = ["create", "append", "region", "rename", "delete"]

def probe_plan(seed, n):
    r = random.Random(seed)
    return [(i, r.choice(PROBE_KINDS)) for i in range(n)]

def region_bytes(i, n=65536):
    return (hashlib.sha256(b"probe%d" % i).digest() * (n // 32 + 1))[:n]

def region_off(i):
    # one of 15 slots, each in its own 2 MiB unit, inside the 32 MiB region.bin
    return ((i % 15) * 2 + 1) << 20

def wait_until(cond, timeout, step=0.005):
    end = time.time() + timeout
    while time.time() < end:
        if cond(): return True
        time.sleep(step)
    return False

def probe_dirs(root, me):
    other = "B" if me == "A" else "A"
    return os.path.join(root, "probes", me), os.path.join(root, "probes", other)

def run_probe(root, me, seed, n, out_path, timeout=30):
    mine, theirs = probe_dirs(root, me); os.makedirs(mine, exist_ok=True)
    big = os.path.join(mine, "region.bin")
    if not os.path.exists(big): open(big, "wb").write(os.urandom(32 << 20)); time.sleep(5)
    log = open(out_path, "a")
    for i, kind in probe_plan(seed, n):
        ack = os.path.join(theirs, "ack-%s-%d" % (kind, i))
        t0 = time.time()
        if kind == "create": open(os.path.join(mine, "c-%d" % i), "wb").write(b"probe %d\n" % i)
        elif kind == "append":
            with open(os.path.join(mine, "append.log"), "ab") as f: f.write(b"line %06d\n" % i)
        elif kind == "region":
            with open(big, "r+b") as f: f.seek(region_off(i)); f.write(region_bytes(i)); f.flush(); os.fsync(f.fileno())
        elif kind == "rename":
            a = os.path.join(mine, "r-%d.a" % i); open(a, "wb").write(b"r"); time.sleep(1.5); t0 = time.time(); os.replace(a, a[:-2] + ".b")
        elif kind == "delete":
            d = os.path.join(mine, "d-%d" % i); open(d, "wb").write(b"d"); time.sleep(1.5); t0 = time.time(); os.remove(d)
        ok = wait_until(lambda: os.path.exists(ack), timeout)
        log.write(json.dumps({"i": i, "kind": kind, "from": me, "rtt_ms": round((time.time() - t0) * 1000, 1) if ok else None}) + "\n"); log.flush()
        time.sleep(0.5)
    log.close()

def run_echo(root, me, seed, n, timeout=60):
    mine, theirs = probe_dirs(root, me); os.makedirs(mine, exist_ok=True)
    seen_lines = 0
    for i, kind in probe_plan(seed, n):
        if kind == "create": cond = lambda: os.path.exists(os.path.join(theirs, "c-%d" % i))
        elif kind == "append":
            seen_lines += 1; want = seen_lines * 12
            cond = lambda: os.path.exists(os.path.join(theirs, "append.log")) and os.path.getsize(os.path.join(theirs, "append.log")) >= want
        elif kind == "region":
            def cond():
                try:
                    with open(os.path.join(theirs, "region.bin"), "rb") as f: f.seek(region_off(i)); return f.read(65536) == region_bytes(i)
                except OSError: return False
        elif kind == "rename": cond = lambda: os.path.exists(os.path.join(theirs, "r-%d.b" % i))
        else:  # delete: wait until the file has shown up on this side, then until it is gone
            wait_until(lambda: os.path.exists(os.path.join(theirs, "d-%d" % i)), timeout)
            cond = lambda: not os.path.exists(os.path.join(theirs, "d-%d" % i))
        wait_until(cond, timeout)
        open(os.path.join(mine, "ack-%s-%d" % (kind, i)), "wb").write(b"ack\n")

def manifest(root):
    out = []
    for dp, dn, fn in os.walk(root):
        dn[:] = sorted(x for x in dn if not x.startswith("."))
        for n in sorted(fn):
            if n.startswith(".") or ".tmp-" in n or n.endswith(".ff.mp4") or n.endswith("-shm"):  # -shm: host-local
                continue
            p = os.path.join(dp, n)
            try: out.append("%s %d %s" % (rel(p, root), os.path.getsize(p), sha(p)))
            except OSError as e: out.append("%s ERROR %r" % (rel(p, root), e))
    return out

def check(ma, mb, la, lb):
    A = dict(l.split(" ", 1) for l in open(ma).read().splitlines() if l); B = dict(l.split(" ", 1) for l in open(mb).read().splitlines() if l)
    diff = sorted(set(A.items()) ^ set(B.items()))
    hashes = {v.split()[-1] for v in A.values()}
    logs = [json.loads(l) for f in (la, lb) for l in open(f) if l.strip()]
    writes = [w for w in logs if "sha" in w and w.get("op") not in ("delete", "rename_from") and w.get("sha")]
    last = {}
    for w in sorted(writes, key=lambda w: w["t"]): last.setdefault(w["path"], {})[w["side"]] = w
    lost_owned, lost_shared, superseded = [], [], 0
    for path, by in last.items():
        for side, w in by.items():
            if w["sha"] in hashes: continue
            other = by.get("B" if side == "A" else "A")
            if any(x.get("path") == path and x["t"] > w["t"] and x.get("base") == w["sha"] for x in writes):
                superseded += 1; continue  # the later writer saw this version: a legitimate overwrite
            if not os.path.basename(path).startswith("ren-") and not any(x.get("path") == path and x.get("op") in ("delete", "rename_from") and x["t"] > w["t"] for x in logs):
                (lost_shared if path.startswith("shared/") else lost_owned).append((path, side, w["op"]))
    conflicts = sorted(p for p in A if "conflict" in p.lower())
    return {"files_A": len(A), "files_B": len(B), "manifest_differences": len(diff), "diff_sample": diff[:12],
            "writes": len(writes), "superseded_ok": superseded, "lost_owned": lost_owned[:20], "n_lost_owned": len(lost_owned),
            "lost_shared": lost_shared[:20], "n_lost_shared": len(lost_shared), "conflict_copies": conflicts[:20], "errors": sum(1 for w in logs if "error" in w)}

if __name__ == "__main__":
    ap = argparse.ArgumentParser(); sp = ap.add_subparsers(dest="cmd", required=True)
    r = sp.add_parser("run"); r.add_argument("--root", required=True); r.add_argument("--side", required=True); r.add_argument("--seed", type=int, required=True)
    r.add_argument("--ops", type=int, default=200); r.add_argument("--pause-ms", default="50,500"); r.add_argument("--log", required=True)
    r.add_argument("--mix", choices=["soak", "stress"], default="soak", help="stress adds in-place media edits and git")
    sd = sp.add_parser("seed"); [sd.add_argument(x, required=True) for x in ("--root", "--side", "--log")]
    sd.add_argument("--seed", type=int, required=True); sd.add_argument("--files", type=int, default=2500)
    sd.add_argument("--dirs", type=int, default=200); sd.add_argument("--budget-mb", type=int, default=1500)
    for name in ("probe", "echo"):
        x = sp.add_parser(name); x.add_argument("--root", required=True); x.add_argument("--side", required=True)
        x.add_argument("--seed", type=int, required=True); x.add_argument("--n", type=int, default=50)
        if name == "probe": x.add_argument("--log", required=True)
    m = sp.add_parser("manifest"); m.add_argument("--root", required=True)
    c = sp.add_parser("check"); [c.add_argument(x, required=True) for x in ("--ma", "--mb", "--la", "--lb")]
    dc = sp.add_parser("dbcheck"); dc.add_argument("--root", required=True)
    a = ap.parse_args()
    if a.cmd == "dbcheck":
        print(json.dumps(dbcheck(a.root), indent=1)); sys.exit(0)
    if a.cmd == "seed":
        made, total = seed_tree(a.root, a.side, a.seed, a.files, a.dirs, a.budget_mb, a.log)
        print("side %s: %d files, %.1f MiB: %s" % (a.side, sum(made.values()), total / 2 ** 20, dict(made))); sys.exit(0)
    if a.cmd == "probe":
        run_probe(a.root, a.side, a.seed, a.n, a.log); sys.exit(0)
    if a.cmd == "echo":
        run_echo(a.root, a.side, a.seed, a.n); sys.exit(0)
    if a.cmd == "run":
        lo, hi = (int(x) for x in a.pause_ms.split(",")); s = Side(a.root, a.side, a.seed, a.log, a.mix); t0 = time.time()
        for _ in range(a.ops):
            s.step(); time.sleep(s.r.randint(lo, hi) / 1000)
        print("side %s: %d ops in %.1f s" % (a.side, a.ops, time.time() - t0))
    elif a.cmd == "manifest":
        print("\n".join(manifest(a.root)))
    else:
        print(json.dumps(check(a.ma, a.mb, a.la, a.lb), indent=1))
