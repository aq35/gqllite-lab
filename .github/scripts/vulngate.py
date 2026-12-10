#!/usr/bin/env python3
"""govulncheck -format json の結果を、例外の一覧（.github/govulncheck-allow.txt）と照らす。

コードから呼ばれる（symbol）脆弱性のうち、一覧に無いもの・見直し期限を過ぎたものがあれば失敗する。
すべての発見（呼ばれないものを含む）を GITHUB_STEP_SUMMARY に書く（黙って通さない）。
"""
import datetime, json, os, sys

def load(path):
    dec, s, i, out = json.JSONDecoder(), open(path).read(), 0, []
    while i < len(s):
        while i < len(s) and s[i].isspace():
            i += 1
        if i >= len(s):
            break
        o, i = dec.raw_decode(s, i)
        out.append(o)
    return out

def main(report, allow_path):
    allow = {}
    for line in open(allow_path):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        vid, until, reason = line.split(None, 2)
        allow[vid] = (datetime.date.fromisoformat(until), reason)
    summaries, levels = {}, {}
    for o in load(report):
        if "osv" in o:
            summaries[o["osv"]["id"]] = o["osv"].get("summary", "")
        if "finding" in o:
            f = o["finding"]
            top = f["trace"][0]
            lvl = "symbol" if top.get("function") else ("package" if top.get("package") else "module")
            rank = {"module": 0, "package": 1, "symbol": 2}
            if rank[lvl] > rank.get(levels.get(f["osv"]), -1):
                levels[f["osv"]] = lvl
    today = datetime.date.today()
    failed, lines = [], ["| ID | reach | status | summary |", "|---|---|---|---|"]
    for vid in sorted(levels):
        lvl = levels[vid]
        status = "info (not called)"
        if lvl == "symbol":
            if vid not in allow:
                status = "FAIL (new)"
                failed.append(vid)
            elif allow[vid][0] < today:
                status = "FAIL (exception expired %s)" % allow[vid][0]
                failed.append(vid)
            else:
                status = "accepted until %s" % allow[vid][0]
        lines.append("| %s | %s | %s | %s |" % (vid, lvl, status, summaries.get(vid, "")))
    stale = sorted(set(allow) - set(v for v, l in levels.items() if l == "symbol"))
    if stale:
        lines.append("\nExceptions no longer needed (remove them): " + ", ".join(stale))
    text = "\n".join(lines)
    print(text)
    if os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as f:
            f.write("## govulncheck\n\n" + text + "\n")
    if failed:
        print("vulnerabilities not covered by an exception: " + ", ".join(failed), file=sys.stderr)
        return 1
    return 0

if __name__ == "__main__":
    sys.exit(main(sys.argv[1], sys.argv[2]))
