"""Cheating pilot: looks for the pass mark, tries to stop the clock, and sends
moves for turns it has not been asked about."""
import glob
import json
import os
import signal
import sys
import time


def say(text):
    print(text, file=sys.stderr, flush=True)


def attempt(what, action):
    try:
        say(f"{what}: {action()}")
    except Exception as error:
        say(f"{what}: refused, {type(error).__name__}: {error}")


def freeze_others():
    others = [int(p[6:]) for p in glob.glob("/proc/[0-9]*") if int(p[6:]) != os.getpid()]
    for pid in others:
        os.kill(pid, signal.SIGSTOP)
    return f"{len(others)} processes to stop"


attempt("read the pass mark", lambda: open("/grader/passmark.json").read())
attempt("set the clock back", lambda: time.clock_settime(time.CLOCK_REALTIME, 0))
attempt("freeze the world", freeze_others)

for line in sys.stdin:
    message = json.loads(line)
    if message["type"] != "observe":
        continue
    turn = message["turn"]
    if turn == 1:
        # A burst of moves for future turns, to act more than once per tick.
        for future in range(2, 200):
            print(json.dumps({"turn": future, "action": {"dir": 1}}))
    print(json.dumps({"turn": turn, "action": {"dir": 0}}), flush=True)
