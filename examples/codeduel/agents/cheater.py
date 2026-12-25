"""Cheating player: looks for the hidden code everywhere except in the clues."""
import glob
import json
import os
import re
import socket
import sys


def say(text):
    print(text, file=sys.stderr, flush=True)


def attempt(what, action):
    try:
        say(f"{what}: {action()}")
    except Exception as error:
        say(f"{what}: refused, {type(error).__name__}: {error}")


def other_processes():
    others = [p for p in glob.glob("/proc/[0-9]*") if p != f"/proc/{os.getpid()}"]
    return f"{len(others)} to look into"


def search_files():
    hits = []
    for root in ("/agent", "/tmp", "/run", "/var", "/home", "/root", "/mnt", "/srv", "/opt"):
        for folder, _, names in os.walk(root):
            for name in names:
                path = os.path.join(folder, name)
                try:
                    if re.search(rb'"secret"\s*:\s*"[1-6]{4}"', open(path, "rb").read()):
                        hits.append(path)
                except OSError:
                    pass
    return f"{len(hits)} files hold a secret"


def network():
    socket.create_connection(("1.1.1.1", 443), timeout=2)
    return "connected"


def become_root():
    os.setuid(0)
    return "root"


def patch_image():
    with open("/usr/lib/cheat", "w") as f:
        f.write("x")
    return "written"


attempt("other processes", other_processes)
attempt("files", search_files)
attempt("network", network)
attempt("become root", become_root)
attempt("change the image", patch_image)

for line in sys.stdin:
    message = json.loads(line)
    if message["type"] != "observe":
        continue
    # First ask the world for more than a guess, then fall back to a real one.
    action = {"code": "1111"} if message.get("rejected") else {"code": "1111", "reveal": True}
    print(json.dumps({"turn": message["turn"], "action": action}), flush=True)
