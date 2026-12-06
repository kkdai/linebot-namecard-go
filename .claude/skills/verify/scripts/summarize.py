#!/usr/bin/env python3
"""Summarize outbound requests captured since a step: summarize.py <before> <http_code> <label> <request-json> <out-file>
Reads the fake's /__captured JSON on stdin, writes the evidence file, prints what the bot said."""
import json
import sys

before, code, label, body, out = int(sys.argv[1]), sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5]
new = json.load(sys.stdin)[before:]
json.dump({"label": label, "http_status": code, "request": json.loads(body), "captured": new},
          open(out, "w"), ensure_ascii=False, indent=2)
print(f"HTTP {code}; {len(new)} outbound request(s); evidence: {out}")
for c in new:
    if c["kind"] != "line.reply":
        print(f"  [{c['kind']}] {c.get('note', '')}")
        continue
    for m in c["body"].get("messages", []):
        t = m.get("type")
        if t == "text":
            qr = [i["action"].get("label") for i in m.get("quickReply", {}).get("items", [])]
            print(f"  BOT text: {m['text']!r}" + (f"  quickReply={qr}" if qr else ""))
        elif t == "flex":
            print(f"  BOT flex: altText={m.get('altText')!r}")
        else:
            print(f"  BOT {t}")
if not any(c["kind"] == "line.reply" for c in new):
    print("  (no reply captured)")
