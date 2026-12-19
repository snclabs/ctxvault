#!/usr/bin/env python3
"""Generates the README diagrams (English and Korean) as SVG.

    python3 docs/images/generate.py
"""
import os

HERE = os.path.dirname(os.path.abspath(__file__))
FONT = "'Pretendard','Noto Sans KR','Segoe UI',Helvetica,Arial,sans-serif"
MONO = "'JetBrains Mono','SFMono-Regular',Consolas,monospace"

STYLE = f"""<style>
 .t{{font-family:{FONT};fill:#0f172a}} .m{{font-family:{MONO};fill:#334155}}
 .h{{font-size:20px;font-weight:700}} .b{{font-size:14px;font-weight:600}} .s{{font-size:12px;fill:#475569}}
 .w{{fill:#ffffff}} .mono{{font-size:11.5px}}
</style>
<defs>
 <marker id="a" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#64748b"/></marker>
 <marker id="ab" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#2563eb"/></marker>
 <linearGradient id="g1" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="#eff6ff"/><stop offset="1" stop-color="#dbeafe"/></linearGradient>
 <linearGradient id="g2" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="#f0fdf4"/><stop offset="1" stop-color="#dcfce7"/></linearGradient>
 <linearGradient id="g3" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="#fff7ed"/><stop offset="1" stop-color="#ffedd5"/></linearGradient>
 <filter id="sh" x="-5%" y="-5%" width="110%" height="120%"><feDropShadow dx="0" dy="2" stdDeviation="3" flood-color="#0f172a" flood-opacity=".10"/></filter>
</defs>"""


def box(x, y, w, h, fill, stroke, r=14):
    return f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{r}" fill="{fill}" stroke="{stroke}" stroke-width="1.5" filter="url(#sh)"/>'


def text(x, y, s, cls="t b", anchor="start"):
    s = s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
    return f'<text x="{x}" y="{y}" class="{cls}" text-anchor="{anchor}">{s}</text>'


def arrow(x1, y1, x2, y2, blue=False, dash=False):
    c = "#2563eb" if blue else "#64748b"
    d = ' stroke-dasharray="6 5"' if dash else ""
    return f'<path d="M{x1},{y1} L{x2},{y2}" stroke="{c}" stroke-width="2" fill="none" marker-end="url(#{"ab" if blue else "a"})"{d}/>'


def pill(x, y, w, label, fill="#ffffff", stroke="#cbd5e1"):
    return (f'<rect x="{x}" y="{y}" width="{w}" height="26" rx="13" fill="{fill}" stroke="{stroke}"/>'
            + text(x + w / 2, y + 17.5, label, "t s", "middle"))


T = {
    "en": {
        "arch_title": "CtxVault architecture",
        "client": "Your application", "client_s": "HTTP or HTTPS, bearer token",
        "node": "CtxVault node", "chunker": "Chunker", "chunker_s": "text · cdc · fixed",
        "store": "Local chunk store", "store_s": "files named by SHA-256 address",
        "mapper": "Address mapper", "mapper_s": "write policy: all · primary · any",
        "disk": "Persistent volume", "disk_s": "chunk bytes stay here",
        "dbs": "Mapping databases — addresses only", "dbs_s": "tables, collections, keys named and created automatically",
        "peer": "Another CtxVault node", "peer_s": "fetches missing chunks by address, verifies, keeps a copy",
        "put": "PUT bytes", "get": "GET bytes",
        "flow_title": "What is stored where",
        "in": "Context (any bytes)", "in_s": "prompt, document, conversation log, JSON…",
        "split": "1. Split", "split_s": "paragraph / sentence aware, lossless",
        "addr": "2. Address", "addr_s": "cv1_ + base32(SHA-256)",
        "files": "3. Local files", "files_s": "written once, deduplicated",
        "map": "4. One record per context in your database — the addresses combined into one map",
        "read": "Read: mapping → addresses → files (or peer) → the exact bytes, verified",
    },
    "ko": {
        "arch_title": "CtxVault 구조",
        "client": "애플리케이션", "client_s": "HTTP 또는 HTTPS, Bearer 토큰",
        "node": "CtxVault 노드", "chunker": "조각기", "chunker_s": "text · cdc · fixed",
        "store": "로컬 조각 저장소", "store_s": "SHA-256 주소를 이름으로 한 파일",
        "mapper": "주소 매퍼", "mapper_s": "쓰기 정책: all · primary · any",
        "disk": "영구 볼륨", "disk_s": "조각 본문은 여기에만",
        "dbs": "매핑 DB — 주소만 저장", "dbs_s": "테이블·컬렉션·키 이름 자동 생성, 없으면 만듦",
        "peer": "다른 CtxVault 노드", "peer_s": "없는 조각을 주소로 받아 검증 후 사본 보관",
        "put": "PUT 바이트", "get": "GET 바이트",
        "flow_title": "무엇이 어디에 저장되나",
        "in": "컨텍스트 (모든 바이트)", "in_s": "프롬프트, 문서, 대화 기록, JSON…",
        "split": "1. 조각화", "split_s": "문단·문장 경계 인식, 무손실",
        "addr": "2. 주소", "addr_s": "cv1_ + base32(SHA-256)",
        "files": "3. 로컬 파일", "files_s": "한 번만 기록, 중복 제거",
        "map": "4. DB에는 컨텍스트당 레코드 하나 — 주소 목록을 하나로 조합한 맵",
        "read": "읽기: 매핑 → 주소 → 파일(또는 다른 노드) → 검증된 원본 바이트",
    },
}

DBS = ["Oracle", "PostgreSQL", "MySQL", "MariaDB", "SQL Server", "SQLite", "Redis", "Valkey",
       "MongoDB", "Cassandra", "ScyllaDB", "DynamoDB", "Elasticsearch", "OpenSearch", "CockroachDB", "TiDB"]


def architecture(lang):
    t = T[lang]
    W, H = 1000, 560
    o = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" width="{W}" height="{H}">', STYLE,
         f'<rect width="{W}" height="{H}" fill="#f8fafc"/>', text(32, 44, t["arch_title"], "t h")]
    # client
    o += [box(32, 90, 220, 84, "#ffffff", "#cbd5e1"), text(52, 124, t["client"]), text(52, 148, t["client_s"], "t s")]
    o += [arrow(252, 118, 318, 118, blue=True), text(285, 108, t["put"], "t s", "middle"),
          arrow(318, 146, 252, 146), text(285, 166, t["get"], "t s", "middle")]
    # node
    o += [box(320, 70, 400, 250, "url(#g1)", "#93c5fd"), text(340, 102, t["node"], "t h")]
    o += [box(342, 120, 170, 66, "#ffffff", "#bfdbfe", 10), text(356, 147, t["chunker"]), text(356, 168, t["chunker_s"], "t s")]
    o += [box(530, 120, 170, 66, "#ffffff", "#bfdbfe", 10), text(544, 147, t["mapper"]), text(544, 168, t["mapper_s"], "t s")]
    o += [box(342, 206, 358, 92, "#ffffff", "#bfdbfe", 10), text(356, 234, t["store"]), text(356, 255, t["store_s"], "t s"),
          text(356, 280, "chunks/ab/cd/cv1_abcd…xyz", "m mono")]
    o += [arrow(427, 186, 427, 206, blue=True), arrow(512, 153, 530, 153, blue=True)]
    # disk
    o += [box(342, 350, 358, 70, "url(#g3)", "#fdba74"), text(360, 380, t["disk"]), text(360, 402, t["disk_s"], "t s"),
          arrow(520, 298, 520, 350, blue=True)]
    # dbs
    o += [box(760, 70, 210, 350, "url(#g2)", "#86efac"), text(776, 100, t["dbs"].split(" —")[0] if lang == "en" else "매핑 DB"),
          text(776, 120, "addresses only" if lang == "en" else "주소만 저장", "t s")]
    for i, name in enumerate(DBS):
        col, row = i % 2, i // 2
        o.append(pill(774 + col * 98, 134 + row * 34, 92, name))
    o += [arrow(700, 153, 760, 153, blue=True)]
    # peer
    o += [box(32, 350, 250, 110, "#ffffff", "#cbd5e1"), text(52, 384, t["peer"]), text(52, 406, t["peer_s"].split(",")[0] if lang == "en" else t["peer_s"], "t s"),
          text(52, 426, "GET /v1/chunks/{address}", "m mono")]
    o += [arrow(282, 400, 342, 260, dash=True)]
    o += [text(32, 498, ("Mapping databases: " if lang == "en" else "매핑 DB: ") + t["dbs_s"], "t s")]
    o += [text(32, 520, "Only addresses, offsets, sizes and versions leave the node; the bytes stay on its volume." if lang == "en"
               else "노드 밖으로 나가는 것은 주소·오프셋·크기·버전뿐이고, 바이트는 노드의 볼륨에 남습니다.", "t s")]
    o.append("</svg>")
    return "\n".join(o)


def flow(lang):
    t = T[lang]
    W, H = 1000, 470
    o = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" width="{W}" height="{H}">', STYLE,
         f'<rect width="{W}" height="{H}" fill="#f8fafc"/>', text(32, 44, t["flow_title"], "t h")]
    o += [box(32, 76, 260, 70, "#ffffff", "#cbd5e1"), text(50, 106, t["in"]), text(50, 128, t["in_s"], "t s")]
    xs = [32, 278, 524]
    labels = [("split", "split_s"), ("addr", "addr_s"), ("files", "files_s")]
    for i, (k, ks) in enumerate(labels):
        x = xs[i]
        o += [box(x, 180, 220, 70, "url(#g1)", "#93c5fd"), text(x + 16, 210, t[k]), text(x + 16, 232, t[ks], "t s")]
        if i < 2:
            o.append(arrow(x + 220, 215, xs[i + 1], 215, blue=True))
    o += [arrow(162, 146, 162, 180, blue=True)]
    # chunk strip
    o += [text(760, 100, "context = chunk₀‖chunk₁‖…", "m mono")]
    cx = 760
    for i, w in enumerate([46, 34, 56, 28, 40]):
        col = ["#bfdbfe", "#bbf7d0", "#fed7aa", "#e9d5ff", "#fecaca"][i]
        o.append(f'<rect x="{cx}" y="112" width="{w}" height="26" rx="4" fill="{col}" stroke="#94a3b8"/>')
        cx += w + 3
    # mapping table
    o += [arrow(744, 215, 790, 215, blue=True), box(790, 180, 178, 70, "url(#g3)", "#fdba74"), text(806, 210, "data_dir/"),
          text(806, 232, "chunks/…/cv1_…", "m mono")]
    o += [box(32, 290, 936, 132, "url(#g2)", "#86efac"), text(50, 318, t["map"])]
    rows = [("ns", "ctx_id", "ver", "chunks", "root_addr", "chunk_map"),
            ("default", "notes", "1734…", "2", "cv1_q8rt…n4", "cvm1:Q1ZNAQK4…  (cv1_7f3k… 4096, cv1_m9ad… 3870)"),
            ("default", "plan", "1735…", "38", "cv1_c2zw…7a", "cvm1:Q1ZNASb7…  (38 addresses, one value)")]
    cols = [50, 150, 250, 340, 410, 560]
    for r, row in enumerate(rows):
        for c, v in enumerate(row):
            o.append(text(cols[c], 346 + r * 24, v, "m mono" if r else "t s"))
    o += [arrow(634, 250, 634, 290, blue=True)]
    o += [text(32, 452, t["read"], "t s")]
    o.append("</svg>")
    return "\n".join(o)


for lang, suffix in (("en", ""), ("ko", ".ko")):
    with open(os.path.join(HERE, f"architecture{suffix}.svg"), "w", encoding="utf-8") as f:
        f.write(architecture(lang))
    with open(os.path.join(HERE, f"storage-flow{suffix}.svg"), "w", encoding="utf-8") as f:
        f.write(flow(lang))
print("ok")
