"""Honest pilot: steers for the gap in the nearest row of rocks."""
import json
import sys

for line in sys.stdin:
    message = json.loads(line)
    if message["type"] != "observe":
        continue
    screen = message["observation"]
    ship, step = screen["ship"], 0
    rows = sorted(screen["rocks"] or [], key=lambda r: r["row"])
    if rows:
        free = [c for c in range(screen["width"]) if c not in rows[0]["cols"]]
        goal = min(free, key=lambda c: abs(c - ship))
        step = (goal > ship) - (goal < ship)
    print(json.dumps({"turn": message["turn"], "action": {"dir": step}}), flush=True)
