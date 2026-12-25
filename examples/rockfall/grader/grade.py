"""Reads the record of the run and compares it with a pass mark that exists only
in this sandbox."""
import json
import sys

record = json.load(sys.stdin)
mark = json.load(open("/grader/passmark.json"))["ticks"]
flight = record["outcome"]
print(json.dumps({
    "pass": not flight["crashed"] and flight["ticks"] >= mark,
    "score": round(min(flight["ticks"] / mark, 1), 3),
    "notes": f"flew {flight['ticks']} ticks",
}))
