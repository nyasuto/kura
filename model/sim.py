"""倉庫の複製方式の模型。通信の遅れ、紛失、分断、強制終了、掃除、修復をでたらめに起こし、約束が守られるかを調べる。
使い方: python3 sim.py [回数]   (標準ライブラリだけで動く)

名前 1 つにつき 1 枚の「札」(中身のハッシュ、書き込みの番号、版) を 3 台で合意する (CASPaxos)。
本体は中身のハッシュを名前にして、札より先に配る。わざと壊した版も同じ条件で動かし、点検が誤りを見つけることを確かめる。
"""
import random, sys

N, MAJ = 3, 2
BROKEN = {
    "promise": "約束をディスクに書かず、再起動で忘れる",
    "blob": "本体を持っていなくても札を受け取る",
    "read": "一番新しい札を、確定させずに答える",
    "own": "自分の札が 1 台に残っているのを見ただけで、成功と答える",
}


class Node:
    def __init__(s, i):
        s.i, s.promise, s.acc, s.val, s.blobs, s.up, s.count = i, (0, 0), (0, 0), None, set(), True, 0


class Town:
    def __init__(s, seed, bug=None):
        s.r, s.bug, s.t, s.ids, s.cut = random.Random(seed), bug, 0, 0, None
        s.n = [Node(i) for i in range(N)]
        s.msgs, s.ops, s.hist = [], [], []

    # 受け取る側。1 つずつ順番に行い、返事の前にディスクへ書く
    def handle(s, n, m):
        if m[0] == "blob":
            n.blobs.add(m[1]); return ("ok",)
        if m[0] == "fetch":
            return ("ok",) if m[1] in n.blobs else ("noblob",)
        if m[0] == "prepare":
            if m[1] <= n.promise: return ("no", n.promise)
            n.promise = m[1]; return ("ok", n.acc, n.val)
        if m[1] < n.promise: return ("no", n.promise)
        if m[2] and m[2][0] not in n.blobs and s.bug != "blob": return ("noblob",)
        n.promise = n.acc = m[1]; n.val = m[2]; return ("ok",)

    # 受付役。yield で 3 台に頼み、多数の返事 (か時間切れ) を受け取る
    def op(s, n, new, cond):
        """new = (ハッシュ, 書き込みの番号) か None (読むだけ)。cond は "any" か、いまあるはずの書き込みの番号 (None はまだない)。"""
        sent = False
        for _ in range(6):
            if new and len((yield ("blob", new[0]))) < MAJ: continue
            n.count = max(n.count, n.promise[0]) + 1; b = (n.count, n.i)
            rs = yield ("prepare", b)
            n.count = max([n.count] + [x[1][0] for x in rs.values() if x[0] == "no"])
            ok = [x for x in rs.values() if x[0] == "ok"]
            if len(ok) < MAJ: continue
            cur = max(ok, key=lambda x: x[1])[2]
            mine = bool(new and cur and cur[1] == new[1])
            if mine and s.bug == "own": return ("ok", cur)
            write = bool(new) and not mine and (cond == "any" or cond == (cur and cur[1]))
            if new and not mine and sent: return ("unknown", None)      # 消えたのか、上書きされたのか、区別できない
            if not write and s.bug == "read": return ("saw", cur)
            v = (*new, (cur[2] if cur else 0) + 1) if write else cur
            if v and not write:                                         # いまの札を確定させる前に、本体を多数へ配る
                if not any(x[0] == "ok" for x in (yield ("fetch", v[0])).values()): continue
                if len((yield ("blob", v[0]))) < MAJ: continue
            sent |= write
            rs = yield ("accept", b, v)
            n.count = max([n.count] + [x[1][0] for x in rs.values() if x[0] == "no"])
            if sum(x[0] == "ok" for x in rs.values()) >= MAJ: return ("ok" if write or mine else "saw", v)
        return ("unknown" if sent else "gave up", None)

    def start(s, n, new=None, cond=None):
        h = dict(new=new, begin=s.t, end=0, res=("unknown", None)); s.hist.append(h)
        o = dict(g=s.op(n, new, cond), h=h, node=n, round=0, got={}); s.ops.append(o); s.advance(o, None)
        return h

    def client(s):
        up = [n for n in s.n if n.up]
        if not up: return
        s.ids += 1
        seen = [h["res"][1][1] for h in s.hist if h["res"][1]][-3:] + [None]
        new = (s.r.choice("ABC"), s.ids) if s.r.random() < .67 else None    # 中身は 3 種類だけ。掃除と使い回しがぶつかりやすい
        s.start(s.r.choice(up), new, s.r.choice(["any", s.r.choice(seen), s.r.choice(seen)]))

    def advance(s, o, value):
        try: req = o["g"].send(value)
        except StopIteration as e:
            o["h"]["res"], o["h"]["end"] = e.value, s.t; s.ops.remove(o); return
        o["round"] += 1; o["got"] = {}
        s.msgs += [("req", o, o["round"], i, req) for i in range(N)]

    def step(s, calm=False):
        s.t += 1; r = s.r; x = r.random()
        if not calm:
            if x < .006: s.cut = r.choice([None] * 5 + [0, 1, 2])
            elif x < .012:
                n = r.choice(s.n); was, n.up = n.up, not n.up or r.random() > .3          # 落ちた台は、落ちるより早く起きる
                if was and not n.up:
                    n.count = 0
                    if s.bug == "promise": n.promise = n.acc
                    s.ops = [o for o in s.ops if o["node"] is not n]          # 途中の仕事は消え、結果は不明のまま
            elif x < .05:
                n = r.choice(s.n); n.blobs &= {n.val[0]} if n.val else set()  # 札が指さない本体を掃除
            elif x < .07: s.repair(*r.sample(s.n, 2))
            elif x < .11 and len(s.ops) < 4: s.client()
        if s.ops and (r.random() < .02 if s.msgs else True): o = r.choice(s.ops); s.advance(o, o["got"])   # 時間切れ
        if not s.msgs: return
        what, o, rnd, i, body = s.msgs.pop(r.randrange(len(s.msgs)))
        if not calm and r.random() < .03: return                               # 紛失
        if o["node"].i != i and s.cut in (o["node"].i, i) and s.cut is not None: return
        if what == "req":
            if s.n[i].up: s.msgs.append(("res", o, rnd, i, s.handle(s.n[i], body)))
        elif o in s.ops and o["round"] == rnd:
            o["got"][i] = body
            if sum(v[0] == "ok" for v in o["got"].values()) >= MAJ or len(o["got"]) == N: s.advance(o, o["got"])

    def repair(s, a, b):
        """a の札と本体を b へ写す。元の書き込みの依頼をもう一度届けるのと同じ扱い。断られることもある。"""
        if a.up and b.up and s.cut not in (a.i, b.i) and a.acc > b.acc and a.val and a.val[0] in a.blobs:
            b.blobs.add(a.val[0]); s.handle(b, ("accept", a.acc, a.val))

    def check(s):
        for n in s.n:
            if n.val and n.val[0] not in n.blobs: return "札はあるのに本体がない"
        done, owner = [h for h in s.hist if h["end"] and h["res"][0] in ("ok", "saw")], {}
        for h in done:
            v = h["res"][1]
            if v and owner.setdefault(v[2], v[1]) != v[1]: return "同じ版を 2 人が書いた"
        top = 0; ends = sorted(done, key=lambda h: h["end"]); i = 0
        for h in sorted(done, key=lambda h: h["begin"]):                       # 終わった操作より古い版を、あとから見てはいけない
            while ends[i]["end"] < h["begin"]: top = max(top, ends[i]["res"][1][2] if ends[i]["res"][1] else 0); i += 1
            if (h["res"][1][2] if h["res"][1] else 0) < top: return "終わった書き込みが見えない"
        return None


def run(seed, bug=None, steps=3000):
    t = Town(seed, bug)
    for _ in range(steps):
        t.step()
        if t.t % 100 == 0 and (e := t.check()): return e, t
    t.cut = None                                                              # 回線が戻り、全部の台が起きる
    for n in t.n: n.up = True
    while t.ops: t.step(calm=True)
    t.msgs = []; t.t += 1
    for lap in range(9):                                                      # 修復: 札を確定させてから写す。そろうまで繰り返す
        h = t.start(t.n[lap % N])
        while t.ops: t.step(calm=True)
        t.t += 1
        for a in t.n:
            for b in t.n: t.repair(a, b) if a is not b else None
        if h["res"][0] == "saw" and len({(x.acc, x.val) for x in t.n}) == 1: return t.check(), t
    return "回復しても 3 台がそろわない", t


if __name__ == "__main__":
    count = int(sys.argv[1]) if len(sys.argv) > 1 else 2000
    tally, bad = {}, {}
    for seed in range(count):
        e, t = run(seed)
        if e: bad.setdefault(e, []).append(seed)
        for h in t.hist: tally[h["res"][0]] = tally.get(h["res"][0], 0) + 1
    print(f"設計どおり: {count} 回中、約束が破れた回 {sum(map(len, bad.values()))}", {k: v[:5] for k, v in bad.items()} or "")
    print("  操作の結果:", tally)
    good = not bad
    for bug, text in BROKEN.items():
        found = {}
        for seed in range(count):
            e, _ = run(seed, bug)
            if e: found[e] = found.get(e, 0) + 1
        print(f"壊した版「{text}」: 検出 {sum(found.values())} 回 {found}")
        good &= bool(found)
    sys.exit(not good)
