"""Print every census fetch for one file in time order; runs of fill messages collapse
into one line. usage: lanes.py <log> <remote path>"""
import re
import sys

log, path = sys.argv[1], sys.argv[2]
MiB = 2 ** 20
run = None


def flush():
    global run
    if run:
        print("%s..%s fill        start %4d..%4d MiB  moved %6.1f  landed %6.1f" % run)
    run = None


for line in open(log, errors="replace"):
    if path not in line or 'msg="census' not in line:
        continue
    if not (f"path={path} " in line or f"prefetch={path} " in line or line.rstrip().endswith(path)):
        continue
    t = re.search(r"time=\S+?T([0-9:.]+)", line).group(1)
    lane = re.search(r'msg="census ([^"]+)"', line).group(1)
    start = int(re.search(r" start=(\d+)", line).group(1))
    n = int(re.search(r" len=(\d+)", line).group(1))
    if lane == "fill":
        w = int(re.search(r" written=(\d+)", line).group(1))
        if run:
            run = (run[0], t, run[2], start // MiB, run[4] + n / MiB, run[5] + w / MiB)
        else:
            run = (t, t, start // MiB, start // MiB, n / MiB, w / MiB)
        continue
    flush()
    print("%s %-12s start %6.1f MiB  len %5.1f" % (t, lane, start / MiB, n / MiB))
flush()
