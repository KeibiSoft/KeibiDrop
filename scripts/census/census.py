"""Byte census of one file's fetches, from a kd debug log.

usage: census.py <kd log> <remote path, e.g. /tm-c1.bin> <file size in bytes>

Each fetch line is one fetch that crossed the wire (start, len): kd's debug lines
"on-demand fetch", "on-demand fetch rest", "read-ahead fetch" and "fill message"
(kd logs at debug level), or the "census <lane>" lines of a census build.
The report gives the bytes per lane, the total against the file size, and the
512 KiB chunks that moved more than once, with the lanes that moved them.
"""
import re
import sys
from collections import Counter, defaultdict

CHUNK = 512 * 1024
MiB = 2 ** 20
LANES = {"on-demand fetch": "on-demand", "on-demand fetch rest": "on-demand rest",
         "read-ahead fetch": "read-ahead", "fill message": "fill"}
KV = re.compile(r'(\w[\w-]*)=("(?:[^"\\]|\\.)*"|\S+)')


def census(lines, path):
    """Returns the fetches of path in lines: bytes and calls per lane, and the lanes
    that moved each 512 KiB chunk."""
    lines = list(lines)
    # A census build logs its own line next to kd's on-demand line for the same fetch:
    # use one source per log, the census lines when there are any.
    census_build = any('msg="census ' in line for line in lines)
    lanes, calls, moved, times = Counter(), Counter(), defaultdict(list), []
    for line in lines:
        f = {k: v.strip('"') for k, v in KV.findall(line)}
        msg = f.get("msg", "")
        if census_build:
            lane = msg[len("census "):] if msg.startswith("census ") else None
        else:
            lane = LANES.get(msg)
        if lane is None or (f.get("path") or f.get("prefetch")) != path:
            continue
        start, n = int(f["start"]), int(f["len"])
        lanes[lane] += n
        calls[lane] += 1
        for c in range(start // CHUNK, (start + n - 1) // CHUNK + 1):
            moved[c].append(lane)
        times.append(f.get("time"))
    return lanes, calls, moved, times


def report(lanes, calls, moved, times, path, size):
    total = sum(lanes.values())
    out = [f"file {path}: {size / MiB:.1f} MiB; fetched {total / MiB:.1f} MiB (ratio {total / size:.3f})"
           + (f"; first {times[0]}, last {times[-1]}" if times else "")]
    for lane in sorted(lanes):
        out.append(f"  {lane:18s} {calls[lane]:5d} fetches  {lanes[lane] / MiB:8.1f} MiB")
    dup = {c: v for c, v in moved.items() if len(v) > 1}
    out.append(f"chunks moved more than once: {len(dup)} of {len(moved)} "
               f"(about {sum(len(v) - 1 for v in dup.values()) * CHUNK / MiB:.1f} MiB extra)")
    for k, n in Counter(" + ".join(sorted(v)) for v in dup.values()).most_common(6):
        out.append(f"  {n:5d} chunks by {k}")
    missing = sum(1 for c in range((size + CHUNK - 1) // CHUNK) if c not in moved)
    out.append(f"chunks never fetched: {missing}")
    return "\n".join(out)


if __name__ == "__main__":
    log, path, size = sys.argv[1], sys.argv[2], int(sys.argv[3])
    with open(log, errors="replace") as fh:
        print(report(*census(fh, path), path, size))
