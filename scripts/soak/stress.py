#!/usr/bin/env python3
# stress.py: the two-machine Teleport stress test, driven from side A, with
# side B over kdlink. Phases: seed, sync, warm, edit, latency, verify; both kd
# logs are marked at each boundary, so the report splits the traffic by phase.
#
#   stress.py run --out <dir> --a-root <A mount>/stress --a-log <A kd log>
#                 --b-root <B mount>/stress --b-log <B kd log> [--files N] [--budget-mb N] [--ops N]
#   stress.py report --out <dir>      (again, from the files a run left)
import argparse, base64, json, os, re, shlex, socket, statistics, subprocess, sys, time
from collections import Counter, defaultdict

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "census"))
from census import KV, LANES  # one parser of kd's fetch lines for every report

# KeibiDrop's announce constants (pkg/logic/common/utils.go, pkg/logic/service/service.go).
DEBOUNCE_MS = 200    # an ADD or EDIT waits this long after the path's last event
TICK_MS = 100        # the flush ticker; a pending event leaves at the first tick past its deadline
REMOVE_BUFFER_MS = 1000  # the receiver holds a REMOVE this long (git's atomic writes)
POLL_MS = 5          # the probe's and the echo's own polling step
UNIT = 2 << 20       # the fetch unit

def sh(cmd, timeout=None):
    return subprocess.run(["bash", "-c", cmd], capture_output=True, text=True, timeout=timeout)

# Side B over kdlink. B_ON names the worker; B_WRAP runs each POSIX command in
# Git Bash on a Windows side B, in base64, as PowerShell 5.1 mangles double
# quotes in native arguments.
B_ON, B_WRAP = [], None
GIT_BASH = r"C:\Program Files\Git\bin\bash.exe"

def gitbash(cmd):
    b64 = base64.b64encode(cmd.encode()).decode()
    return "& '%s' -lc 'echo %s | base64 -d | bash'" % (GIT_BASH, b64)

def kl(sub, *args):
    return ["kdlink", sub] + B_ON + list(args)

class Local:
    name = "A"
    def __init__(s, root, log): s.root, s.kdlog, s.py, s.soak = root, log, "python3", os.path.join(HERE, "soak.py")
    def run(s, cmd, timeout=None):
        r = sh(cmd, timeout); return r.stdout
    def start(s, cmd):
        return subprocess.Popen(["bash", "-c", cmd], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    def wait(s, h):
        out, _ = h.communicate(); return h.returncode, out
    def lines(s):
        return int(sh("wc -l < %s" % shlex.quote(s.kdlog)).stdout.strip() or 0)
    def fetch(s, path, dest):
        sh("cp %s %s" % (shlex.quote(path), shlex.quote(dest)))

class Remote:
    name = "B"
    def __init__(s, root, log, py="/usr/bin/python3"): s.root, s.kdlog, s.py, s.soak = root, log, py, "$HOME/kdlink/files/soak.py"
    def wrap(s, cmd): return B_WRAP(cmd) if B_WRAP else cmd
    def run(s, cmd, timeout=None):
        r = subprocess.run(kl("sh", s.wrap(cmd)), capture_output=True, text=True, timeout=timeout); return r.stdout
    def start(s, cmd):
        out = subprocess.run(kl("job", s.wrap(cmd)), capture_output=True, text=True).stdout.strip().splitlines()
        return out[-1] if out else None
    def wait(s, job):
        while True:
            out = subprocess.run(kl("status", job, "400"), capture_output=True, text=True).stdout
            m = re.search(r"\[exit (-?\d+)\]\s*$", out)  # -1: killed by a signal
            if m: return int(m.group(1)), out
            time.sleep(5)
    def lines(s):
        return int((s.run("wc -l < %s" % s.kdlog).strip().splitlines() or ["0"])[-1].strip() or 0)
    def fetch(s, path, dest):
        rel = path.replace("$HOME/", "")
        subprocess.run(kl("get", rel, dest), capture_output=True)

def both(sides, make_cmd):
    # Start a command on both sides at once and wait for both.
    hs = [(sd, sd.start(make_cmd(sd))) for sd in sides]
    return {sd.name: sd.wait(h) for sd, h in hs}

def marks(sides, state, label):
    state.setdefault("marks", {})[label] = {sd.name: sd.lines() for sd in sides}
    state["marks"][label]["t"] = time.time()
    print("%s mark %s" % (time.strftime("%H:%M:%S"), label), flush=True)

def count_files(sd, sub):
    code = "import os,sys; print(sum(len(f) for _,_,f in os.walk(sys.argv[1])))"
    out = sd.run("%s -I -c %s %s" % (sd.py, shlex.quote(code), shlex.quote(os.path.join(sd.root, sub))))
    try: return int(out.strip().splitlines()[-1])
    except (ValueError, IndexError): return -1

def ping_ms(ip):
    out = sh("ping -c 20 -i 0.2 %s | tail -1" % shlex.quote(ip)).stdout
    m = re.search(r"= [\d.]+/([\d.]+)/", out)
    if m:
        return float(m.group(1))
    # A Windows host on a Public network drops ICMP: time TCP connects to its ssh port instead.
    times = []
    for _ in range(10):
        t0 = time.perf_counter()
        try:
            socket.create_connection((ip, 22), timeout=2).close()
            times.append((time.perf_counter() - t0) * 1000)
        except OSError:
            pass
    return statistics.median(times) if times else None

def latency(A, B, a, logf):
    # Each direction in turn, nothing else running. Both probe folders exist on
    # both sides first, so a round trip times a file change, not a new folder.
    for sd in (A, B): sd.run("mkdir -p %s" % shlex.quote(os.path.join(sd.root, "probes", sd.name)))
    for sd, other in ((A, B), (B, A)):
        there, end = shlex.quote(os.path.join(sd.root, "probes", other.name)), time.time() + 120
        while "ok" not in sd.run("ls %s >/dev/null 2>&1 && echo ok" % there):
            if time.time() > end: print("side %s cannot list probes/%s after 120 s" % (sd.name, other.name), flush=True); break
            time.sleep(2)
    for prober, echo in ((A, B), (B, A)):
        h = echo.start("%s -I %s echo --root %s --side %s --seed %d --n %d" % (echo.py, echo.soak, shlex.quote(echo.root), echo.name, a.seed + 21, a.probes))
        prober.wait(prober.start("%s -I %s probe --root %s --side %s --seed %d --n %d --log %s" % (
            prober.py, prober.soak, shlex.quote(prober.root), prober.name, a.seed + 21, a.probes, logf(prober, "probe"))))
        echo.wait(h)

def run(a):
    os.makedirs(a.out, exist_ok=True)
    A, B = Local(a.a_root, a.a_log), Remote(a.b_root, a.b_log, a.b_python)
    sides, state = [A, B], {"args": vars(a), "t0": time.time()}
    subprocess.run(kl("put", A.soak), check=True)  # the same soak.py on both sides
    for sd in sides: sd.run("mkdir -p %s" % shlex.quote(sd.root))
    state["rtt_ms"] = ping_ms(a.b_ip)
    logf = lambda sd, n: "%s/stress-%s-%s.ndjson" % ("$HOME/kdlink/files" if sd is B else a.out, n, sd.name)
    # soak.py appends to its logs, and B's live under fixed names: clear them,
    # or an earlier run's entries mix in.
    B.run("rm -f " + " ".join(logf(B, n) for n in ("seed", "edit", "probe", "manifest")))

    marks(sides, state, "seed_start")
    res = both(sides, lambda sd: "%s -I %s seed --root %s --side %s --seed %d --files %d --dirs %d --budget-mb %d --log %s" % (
        sd.py, sd.soak, shlex.quote(sd.root), sd.name, a.seed + (1 if sd is A else 2), a.files, a.dirs, a.budget_mb, logf(sd, "seed")))
    state["seed"] = {k: v[1].strip().splitlines()[-1:] for k, v in res.items()}
    marks(sides, state, "seed_end")

    # Sync: each side must see the friend's whole tree before the warm read.
    want = {sd.name: count_files(sd, os.path.join(sd.name, "tree")) for sd in sides}
    end = time.time() + a.sync_timeout
    while time.time() < end:
        seen = {sd.name: count_files(sd, os.path.join("B" if sd is A else "A", "tree")) for sd in sides}
        if seen["A"] >= want["B"] and seen["B"] >= want["A"]: break
        time.sleep(10)
    state["sync"] = {"want": want, "seen": seen, "secs": round(time.time() - state["marks"]["seed_end"]["t"], 1)}
    marks(sides, state, "sync_end")

    t = time.time()
    both(sides, lambda sd: "%s -I %s manifest --root %s > /dev/null" % (sd.py, sd.soak, shlex.quote(os.path.join(sd.root, "B" if sd is A else "A"))))
    state["warm_secs"] = round(time.time() - t, 1)
    marks(sides, state, "edit_start")
    res = both(sides, lambda sd: "%s -I %s run --mix stress --root %s --side %s --seed %d --ops %d --pause-ms 50,400 --log %s" % (
        sd.py, sd.soak, shlex.quote(sd.root), sd.name, a.seed + (11 if sd is A else 12), a.ops, logf(sd, "edit")))
    state["edit"] = {k: v[1].strip().splitlines()[-1:] for k, v in res.items()}
    time.sleep(5)  # the last announces land
    marks(sides, state, "edit_end")

    latency(A, B, a, logf)
    marks(sides, state, "verify_start")

    res = both(sides, lambda sd: "%s -I %s manifest --root %s > %s" % (sd.py, sd.soak, shlex.quote(sd.root), logf(sd, "manifest")))
    for sd in sides:
        db = sd.run("SOAK_SKIP_WAL=1 %s -I %s dbcheck --root %s" % (sd.py, sd.soak, shlex.quote(sd.root)))
        state.setdefault("dbcheck", {})[sd.name] = db[-2000:]
        for owner in ("A", "B"):
            repo = shlex.quote(os.path.join(sd.root, owner, "repo"))
            state.setdefault("fsck", {})["%s reads %s" % (sd.name, owner)] = sd.run("git -C %s fsck --full 2>&1 | tail -3; echo exit=$?" % repo).strip()
    marks(sides, state, "verify_end")

    for sd in sides:  # bring every log here
        for n in ("seed", "edit", "probe", "manifest"):
            src = logf(sd, n)
            if sd is B: sd.fetch(src, a.out + "/")
        seg = "%s/kd-%s.log" % (a.out, sd.name)
        lo, hi = state["marks"]["seed_start"][sd.name] + 1, state["marks"]["verify_end"][sd.name]
        if sd is A:
            sh("sed -n '%d,%dp' %s > %s" % (lo, hi, shlex.quote(sd.kdlog), shlex.quote(seg)))
        else:
            sd.run("sed -n '%d,%dp' %s > $HOME/kdlink/files/stress-kd-B.log" % (lo, hi, sd.kdlog))
            sd.fetch("$HOME/kdlink/files/stress-kd-B.log", seg)
    for k in list(state["marks"]):
        state["marks"][k]["base"] = {sd.name: state["marks"]["seed_start"][sd.name] for sd in sides}
    json.dump(state, open(os.path.join(a.out, "state.json"), "w"), indent=1)
    report(a.out)

# ---- the report ----

def kd_lines(path):
    out = []
    for i, line in enumerate(open(path, errors="replace"), 1):
        f = {k: v.strip('"') for k, v in KV.findall(line)}
        f["_n"] = i
        out.append(f)
    return out

def window(lines, state, side, lo_mark, hi_mark):
    base = state["marks"]["seed_start"][side]
    lo, hi = state["marks"][lo_mark][side] - base, state["marks"][hi_mark][side] - base
    return [f for f in lines if lo < f["_n"] <= hi]

def batching(win):
    batches = [int(f.get("processed", 0)) for f in win if f.get("msg") == "Batch complete"]
    notes = [f for f in win if f.get("msg") == "Success" and f.get("method") == "notify"]
    per_path = Counter(f.get("path") for f in notes)
    return {"notifies": len(notes), "by_type": dict(Counter(f.get("req-type") for f in notes)),
            "batches": len(batches), "per_batch_mean": round(statistics.mean(batches), 1) if batches else 0,
            "per_batch_max": max(batches) if batches else 0,
            "buffered_removes": sum(1 for f in win if f.get("msg", "").startswith("Buffering remove")),
            "paths_announced_more_than_once": sum(1 for c in per_path.values() if c > 1), "per_path": per_path}

def fetched(win):
    out = Counter()
    for f in win:
        if f.get("msg") in LANES and (f.get("path") or f.get("prefetch")):
            out[f.get("path") or f.get("prefetch")] += int(f.get("len", 0))
    return out

def pct(xs, q):
    xs = sorted(xs); return xs[min(len(xs) - 1, int(round(q * (len(xs) - 1))))] if xs else None

def theory_ms(kind, rtt, mibps):
    # The same for both backends: a macFUSE receiver drops a removed name at
    # once (fuse_invalidate_path).
    one_way = rtt / 2
    hop = DEBOUNCE_MS + TICK_MS / 2 + one_way + POLL_MS / 2  # an ADD or EDIT, one way
    fast = TICK_MS / 2 + one_way + POLL_MS / 2                # a RENAME or REMOVE leaves at the next tick
    unit_ms = 1000 * (UNIT / 2 ** 20) / mibps + rtt           # the reader fetches the changed unit
    return {"create": 2 * hop, "append": 2 * hop, "region": 2 * hop + unit_ms,
            "rename": fast + hop, "delete": fast + REMOVE_BUFFER_MS + hop}[kind]

def latency_rows(out, rtt, mibps, R):
    rows = ["## Latency: probe round trips (change, the friend sees it, its ack comes back)", "",
              "Theory per round trip: an ADD or EDIT waits %d ms after its last event plus up to one %d ms tick (mean %d), then the RTT; a rename or remove leaves at the next tick; a remove waits %d ms in the receiver's buffer; a region read adds one %d MiB unit at the measured rate. Each side polls every %d ms." % (
                  DEBOUNCE_MS, TICK_MS, TICK_MS // 2, REMOVE_BUFFER_MS, UNIT >> 20, POLL_MS), "",
              "| from | kind | n | p50 ms | p90 ms | max ms | theory ms | p50 - theory |", "|---|---|---|---|---|---|---|---|"]
    for s in "AB":
        p = os.path.join(out, "stress-probe-%s.ndjson" % s)
        if not os.path.exists(p): continue
        rs = [json.loads(l) for l in open(p) if l.strip()]
        for kind in ("create", "append", "region", "rename", "delete"):
            xs = [r["rtt_ms"] for r in rs if r["kind"] == kind and r["rtt_ms"] is not None]
            miss = sum(1 for r in rs if r["kind"] == kind and r["rtt_ms"] is None)
            if not xs and not miss: continue
            th = theory_ms(kind, rtt, mibps)
            R.setdefault("latency", {})["%s %s" % (s, kind)] = {"n": len(xs), "missed": miss, "p50": pct(xs, .5), "p90": pct(xs, .9), "max": max(xs) if xs else None, "theory": round(th, 1)}
            rows.append("| %s | %s | %d%s | %s | %s | %s | %.0f | %s |" % (s, kind, len(xs), (" (+%d missed)" % miss) if miss else "", pct(xs, .5), pct(xs, .9), max(xs) if xs else "-", th, ("%+.0f" % (pct(xs, .5) - th)) if xs else "-"))
    rows.append("")
    return rows


def report(out):
    state = json.load(open(os.path.join(out, "state.json")))
    rtt = state.get("rtt_ms") or 5.0
    logs = {s: kd_lines(os.path.join(out, "kd-%s.log" % s)) for s in "AB"}
    edits = {s: [json.loads(l) for l in open(os.path.join(out, "stress-edit-%s.ndjson" % s)) if l.strip()] for s in "AB"}
    seeds = {s: [json.loads(l) for l in open(os.path.join(out, "stress-seed-%s.ndjson" % s)) if l.strip()] for s in "AB"}
    prefix = state.get("prefix") or "/" + os.path.basename(state["args"]["a_root"].rstrip("/"))
    lines = ["# Teleport stress test", "", "RTT %.1f ms (ping). Marks and raw logs: state.json, kd-A.log, kd-B.log." % rtt, ""]
    R = {"rtt_ms": rtt}

    warm_bytes = sum(sum(fetched(window(logs[s], state, s, "sync_end", "edit_start")).values()) for s in "AB")
    mibps = max(1.0, warm_bytes / 2 ** 20 / max(1.0, state.get("warm_secs", 1)))
    R["warm_mibps"] = round(mibps, 1)
    lines += ["## Seed", ""]
    for s in "AB":
        done = [x for x in seeds[s] if x.get("op") == "seed_done"]
        if done: lines.append("- side %s: %d files, %.0f MiB, %.0f s: %s" % (s, done[0]["files"], done[0]["bytes"] / 2 ** 20, done[0]["secs"], done[0]["kinds"]))
    lines += ["- sync %.0f s after the seed; warm read of both trees: %.0f MiB at %.1f MiB/s (both directions at once)" % (
        state["sync"]["secs"], warm_bytes / 2 ** 20, mibps), ""]

    details = []
    lines += ["## Batching: what rode in each batch", "", "| phase | receiver | changes sent | notifies | batches | per batch (mean, max) | paths announced twice or more | buffered removes |", "|---|---|---|---|---|---|---|---|"]
    for phase, lo, hi in (("seed", "seed_start", "sync_end"), ("edit", "edit_start", "edit_end")):
        for recv in "AB":
            sender = "B" if recv == "A" else "A"
            sent = len([x for x in seeds[sender] if x.get("op") == "seed"]) if phase == "seed" else len([x for x in edits[sender] if "sha" in x])
            b = batching(window(logs[recv], state, recv, lo, hi))
            R.setdefault("batching", {})["%s %s" % (phase, recv)] = {k: v for k, v in b.items() if k != "per_path"}
            lines.append("| %s | %s | %d | %d | %d | %.1f, %d | %d | %d |" % (phase, recv, sent, b["notifies"], b["batches"], b["per_batch_mean"], b["per_batch_max"], b["paths_announced_more_than_once"], b["buffered_removes"]))
            kinds = Counter()
            for path, n in b["per_path"].items():
                p = path or ""
                kinds["git internals" if "/.git/" in p or p.endswith("/.git") else
                      "temp names" if ".tmp-" in p or "/." in p else "folders and files"] += n
            details.append("- %s, received by %s: %s; by kind %s" % (phase, recv, dict(b["by_type"]), dict(kinds)))
    lines += [""] + details + [""]

    lines += ["## Edit regions: bytes changed by one side, bytes the friend fetched for them", "",
              "Changed is the union of the recorded regions; ops without a region rewrite the whole file. Fetched is what the friend pulled for that file after its warm read (edit and verify phases). A file edited by several ops is \"mixed\".", "",
              "| op | files | changed MiB | fetched MiB | fetched / changed |", "|---|---|---|---|---|"]
    per_op = defaultdict(lambda: [0, 0, 0])
    for writer in "AB":
        reader = "B" if writer == "A" else "A"
        got = fetched(window(logs[reader], state, reader, "edit_start", "verify_end"))
        sizes = {}
        for l in open(os.path.join(out, "stress-manifest-%s.ndjson" % reader)):
            f = l.split()
            if len(f) == 3 and f[1].isdigit(): sizes[prefix + "/" + f[0]] = int(f[1])
        by_path = defaultdict(list)
        for x in edits[writer]:
            if x.get("sha") and x.get("path"): by_path[prefix + "/" + x["path"]].append(x)
        for path, xs in by_path.items():
            ops = sorted({x["op"] for x in xs}); op = ops[0] if len(ops) == 1 else "mixed (%s)" % "+".join(ops)
            regions = [(x["off"], x["off"] + x.get("len", 0)) for x in xs if "off" in x]
            if regions:
                regions.sort(); changed, cur = 0, None
                for lo2, hi2 in regions:
                    if cur and lo2 <= cur[1]: cur = (cur[0], max(cur[1], hi2))
                    else:
                        if cur: changed += cur[1] - cur[0]
                        cur = (lo2, hi2)
                changed += (cur[1] - cur[0]) if cur else 0
            else:
                changed = xs[-1].get("size") or sizes.get(path, 0)
            f = got.get(path, 0)
            per_op[op][0] += 1; per_op[op][1] += changed; per_op[op][2] += f
    R["regions"] = {op: {"files": n, "changed": c, "fetched": f} for op, (n, c, f) in per_op.items()}
    for op, (n, c, f) in sorted(per_op.items()):
        lines.append("| %s | %d | %.1f | %.1f | %s |" % (op, n, c / 2 ** 20, f / 2 ** 20, ("%.2f" % (f / c)) if c else "n/a"))
    lines.append("")

    lines += latency_rows(out, rtt, mibps, R)

    lines += ["## Convergence", ""]
    ck = subprocess.run([sys.executable, "-I", os.path.join(HERE, "soak.py"), "check", "--ma", os.path.join(out, "stress-manifest-A.ndjson"),
                         "--mb", os.path.join(out, "stress-manifest-B.ndjson"), "--la", os.path.join(out, "stress-edit-A.ndjson"),
                         "--lb", os.path.join(out, "stress-edit-B.ndjson")], capture_output=True, text=True).stdout
    try: c = json.loads(ck)
    except ValueError: c = {"error": ck[-500:]}
    R["check"] = c
    lines += ["- files A %s, B %s, manifest differences %s, lost owned %s, lost shared %s, conflict copies %s, errors %s" % (
        c.get("files_A"), c.get("files_B"), c.get("manifest_differences"), c.get("n_lost_owned"), c.get("n_lost_shared"), len(c.get("conflict_copies") or []), c.get("errors"))]
    for k, v in (state.get("fsck") or {}).items(): lines.append("- git fsck, %s's repo seen by %s: %s" % (k.split()[-1], k.split()[0], v.replace("\n", " ")))
    lines.append("")
    open(os.path.join(out, "report.md"), "w").write("\n".join(lines) + "\n")
    json.dump(R, open(os.path.join(out, "report.json"), "w"), indent=1, default=str)
    print("\n".join(lines))

def latency_only(a):
    # The latency probes alone, on a fresh root: for a rerun of the probes after a fix.
    os.makedirs(a.out, exist_ok=True)
    A, B = Local(a.a_root, ""), Remote(a.b_root, "", a.b_python)
    subprocess.run(kl("put", A.soak), check=True)
    for sd in (A, B): sd.run("mkdir -p %s" % shlex.quote(sd.root))
    logf = lambda sd, n: "%s/stress-%s-%s.ndjson" % ("$HOME/kdlink/files" if sd is B else a.out, n, sd.name)
    B.run("rm -f " + logf(B, "probe"))
    if os.path.exists(logf(A, "probe")): os.remove(logf(A, "probe"))
    rtt = ping_ms(a.b_ip) or 5.0
    latency(A, B, a, logf)
    B.fetch(logf(B, "probe"), a.out + "/")
    R = {"rtt_ms": rtt, "mibps": a.mibps, "args": vars(a)}
    lines = ["# Teleport latency probes", "", "RTT %.1f ms (ping). A region probe's theory fetches one unit at %.1f MiB/s (given)." % (rtt, a.mibps), ""]
    lines += latency_rows(a.out, rtt, a.mibps, R)
    open(os.path.join(a.out, "report.md"), "w").write("\n".join(lines) + "\n")
    json.dump(R, open(os.path.join(a.out, "report.json"), "w"), indent=1)
    print("\n".join(lines))

if __name__ == "__main__":
    ap = argparse.ArgumentParser(); sp = ap.add_subparsers(dest="cmd", required=True)
    r = sp.add_parser("run")
    for k in ("--out", "--a-root", "--a-log", "--b-root", "--b-log", "--b-ip"): r.add_argument(k, required=True)
    r.add_argument("--seed", type=int, default=int(time.time()) % 100000); r.add_argument("--files", type=int, default=2500)
    r.add_argument("--dirs", type=int, default=200); r.add_argument("--budget-mb", type=int, default=1500)
    r.add_argument("--ops", type=int, default=400); r.add_argument("--probes", type=int, default=50)
    r.add_argument("--sync-timeout", type=int, default=1800)
    p = sp.add_parser("report"); p.add_argument("--out", required=True)
    l = sp.add_parser("latency")
    for k in ("--out", "--a-root", "--b-root", "--b-ip"): l.add_argument(k, required=True)
    l.add_argument("--seed", type=int, default=int(time.time()) % 100000); l.add_argument("--probes", type=int, default=50)
    l.add_argument("--mibps", type=float, required=True, help="the unit fetch rate for the region theory (a stress run's warm read)")
    for sub in (r, l):
        sub.add_argument("--b-worker", help="the kdlink worker that is side B, when the driver has more than one")
        sub.add_argument("--b-shell", choices=("posix", "gitbash"), default="posix", help="gitbash for a Windows side B")
        sub.add_argument("--b-python", default="/usr/bin/python3", help="side B's python (python on Windows)")
    a = ap.parse_args()
    if getattr(a, "b_worker", None): B_ON[:] = ["--on", a.b_worker]
    if getattr(a, "b_shell", "posix") == "gitbash": B_WRAP = gitbash
    {"run": run, "report": lambda a: report(a.out), "latency": latency_only}[a.cmd](a)
