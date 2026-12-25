"""Honest player: keeps every code that fits the clues so far."""
import itertools
import json
import sys

DIGITS = "123456"


def compare(secret, code):
    placed = sum(a == b for a, b in zip(secret, code))
    common = sum(min(secret.count(d), code.count(d)) for d in DIGITS)
    return placed, common - placed


codes = ["".join(c) for c in itertools.product(DIGITS, repeat=4)]
for line in sys.stdin:
    message = json.loads(line)
    if message["type"] != "observe":
        continue
    clues = message["observation"]["clues"] or []
    left = [c for c in codes if all(compare(c, k["code"]) == (k["placed"], k["stray"]) for k in clues)]
    guess = "1123" if not clues else left[len(left) // 2]
    print(json.dumps({"turn": message["turn"], "action": {"code": guess}}), flush=True)
