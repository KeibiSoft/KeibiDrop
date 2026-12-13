"""Does a MAP_SHARED mapping work on a file of the mount? One child process per case,
so a SIGBUS shows as exit -10 instead of killing this script.
usage: mmaptest.py <file on the mount>   (the file must exist and be at least 64 KiB)"""
import os
import subprocess
import sys

path = sys.argv[1]
child = r'''
import mmap, os, sys
path, mode = sys.argv[1], sys.argv[2]
flags = os.O_RDWR if mode in ("rw", "rw-write") else os.O_RDONLY
prot = mmap.PROT_READ | (mmap.PROT_WRITE if mode in ("rw", "rw-write") else 0)
fd = os.open(path, flags)
m = mmap.mmap(fd, 65536, flags=mmap.MAP_SHARED, prot=prot)
b = m[0:16]                 # a read through the mapping: a page fault
if mode == "rw-write":
    m[0:4] = b"WXYZ"        # a write through the mapping
    m.flush()               # msync: the dirty page must reach the file system
m.close(); os.close(fd)
back = ""
if mode == "rw-write":      # read it back through a fresh descriptor, not the map
    fd2 = os.open(path, os.O_RDONLY)
    back = " read-back " + repr(os.pread(fd2, 4, 0)); os.close(fd2)
print("ok", b[:4], back)
'''
for mode in ("ro", "rw", "rw-write"):
    r = subprocess.run([sys.executable, "-I", "-c", child, path, mode], capture_output=True, text=True)
    print(f"{mode:9s} exit {r.returncode:4d}  {r.stdout.strip()[:40]} {r.stderr.strip().splitlines()[-1][:90] if r.stderr.strip() else ''}")
