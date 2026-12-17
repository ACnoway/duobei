#!/usr/bin/env python3
"""
P0 0.01 Reproducible SQLite WAL + bind-mount site fixture generator and verifier.

Creates deterministic site states b1, b2, b3 containing:
- SQLite database in WAL mode with business records
- Uploaded attachments (small, medium binary, Chinese filenames)
- Symlink, empty directory, restricted permission file
- Manifests (path, size, sha256, symlink target, DB assertions)
- Optional tiny HTTP health server & WAL writer for P0 0.04 testing
"""
import argparse
import hashlib
import json
import os
import sqlite3
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def init_db(db_path: Path):
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(db_path))
    conn.execute("PRAGMA journal_mode=WAL;")
    conn.execute("PRAGMA synchronous=NORMAL;")
    conn.execute("""
        CREATE TABLE IF NOT EXISTS articles (
            id INTEGER PRIMARY KEY,
            title TEXT NOT NULL,
            attachment TEXT,
            batch_tag TEXT NOT NULL,
            updated_at TEXT NOT NULL
        )
    """)
    conn.commit()
    return conn


def apply_state(root: Path, state: str):
    data_dir = root / "data"
    uploads = root / "uploads"
    docs_cn = uploads / "文档"
    empty_dir = uploads / "empty-dir"
    data_dir.mkdir(parents=True, exist_ok=True)
    docs_cn.mkdir(parents=True, exist_ok=True)
    empty_dir.mkdir(parents=True, exist_ok=True)

    db_path = data_dir / "app.db"
    conn = init_db(db_path)

    # Always write deterministic base files for b1
    (uploads / "welcome.txt").write_text("duobei fixture b1 welcome\n", encoding="utf-8")
    (docs_cn / "会议记录.txt").write_text("第一批：多节点备份面板测试记录\n", encoding="utf-8")
    (uploads / "sample.bin").write_bytes(bytes([(i * 31) % 256 for i in range(65536)]))
    secret_cfg = data_dir / "restricted.conf"
    secret_cfg.write_text("mode=fixture\n", encoding="utf-8")
    try:
        os.chmod(secret_cfg, 0o600)
    except OSError:
        pass

    link_path = uploads / "latest-note.lnk"
    if link_path.is_symlink() or link_path.exists():
        link_path.unlink()
    try:
        os.symlink("文档/会议记录.txt", link_path)
    except OSError:
        # Windows without symlink privilege fallback: write marker file
        link_path.write_text("symlink:文档/会议记录.txt", encoding="utf-8")

    conn.execute("DELETE FROM articles")
    conn.execute(
        "INSERT INTO articles(id, title, attachment, batch_tag, updated_at) VALUES (1, ?, ?, 'b1', '2026-12-14T00:00:00Z')",
        ("初始站点文档", "uploads/welcome.txt"),
    )
    conn.execute(
        "INSERT INTO articles(id, title, attachment, batch_tag, updated_at) VALUES (2, ?, ?, 'b1', '2026-12-14T00:00:00Z')",
        ("中文会议纪要", "uploads/文档/会议记录.txt"),
    )

    if state in ("b2", "b3"):
        # b2: modify record, delete welcome.txt, add b2 attachment
        old = uploads / "welcome.txt"
        if old.exists():
            old.unlink()
        (uploads / "photo-b2.bin").write_bytes(bytes([(i * 17 + 7) % 256 for i in range(131072)]))
        (docs_cn / "会议记录.txt").write_text("第二批：已更新记录并删除旧附件\n", encoding="utf-8")
        conn.execute(
            "UPDATE articles SET title = ?, attachment = ?, batch_tag = 'b2', updated_at = '2026-12-15T00:00:00Z' WHERE id = 1",
            ("更新后的站点文档", "uploads/photo-b2.bin"),
        )
        conn.execute(
            "INSERT INTO articles(id, title, attachment, batch_tag, updated_at) VALUES (3, ?, ?, 'b2', '2026-12-15T00:00:00Z')",
            ("第二批新增文章", "uploads/photo-b2.bin"),
        )

    if state == "b3":
        # b3: modify record 3 and add small note for incremental mid-point testing
        (uploads / "delta-b3.txt").write_text("b3 incremental delta payload\n", encoding="utf-8")
        conn.execute(
            "UPDATE articles SET title = ?, batch_tag = 'b3', updated_at = '2026-12-16T00:00:00Z' WHERE id = 3",
            ("第三批修订文章",),
        )

    conn.commit()
    conn.close()


def generate_manifest(root: Path, state: str) -> dict:
    entries = []
    skip_db_files = {"data/app.db", "data/app.db-wal", "data/app.db-shm", "data/app.db-journal"}
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        filenames.sort()
        rel_dir = Path(dirpath).relative_to(root).as_posix()
        if rel_dir != "." and not dirnames and not filenames:
            entries.append({"path": rel_dir, "kind": "empty_dir"})
        for name in filenames:
            p = Path(dirpath) / name
            rel = p.relative_to(root).as_posix()
            if rel in skip_db_files:
                continue
            if p.is_symlink():
                entries.append({"path": rel, "kind": "symlink", "target": os.readlink(p)})
            else:
                entries.append({
                    "path": rel,
                    "kind": "file",
                    "bytes": p.stat().st_size,
                    "sha256": sha256_file(p),
                })

    conn = sqlite3.connect(str(root / "data" / "app.db"))
    rows = conn.execute(
        "SELECT id, title, attachment, batch_tag, updated_at FROM articles ORDER BY id"
    ).fetchall()
    integrity = conn.execute("PRAGMA integrity_check").fetchone()[0]
    conn.close()

    return {
        "state": state,
        "entries": entries,
        "db": {
            "integrity": integrity,
            "articles": [
                {"id": r[0], "title": r[1], "attachment": r[2], "batchTag": r[3], "updatedAt": r[4]}
                for r in rows
            ],
        },
    }


def verify_restored(restored_root: Path, manifest_path: Path):
    expected = json.loads(manifest_path.read_text(encoding="utf-8"))
    actual = generate_manifest(restored_root, expected["state"])
    if actual["db"]["integrity"] != "ok":
        raise SystemExit(f"DB integrity check failed: {actual['db']['integrity']}")
    if actual["db"]["articles"] != expected["db"]["articles"]:
        raise SystemExit(
            f"DB records mismatch:\nexpected={expected['db']['articles']}\nactual={actual['db']['articles']}"
        )
    if actual["entries"] != expected["entries"]:
        raise SystemExit(
            f"File manifest mismatch:\nexpected={json.dumps(expected['entries'], ensure_ascii=False)}\nactual={json.dumps(actual['entries'], ensure_ascii=False)}"
        )
    print(f"OK: restored state {expected['state']} matches manifest ({len(actual['entries'])} entries, {len(actual['db']['articles'])} rows)")


def serve_health(root: Path, port: int, wal_writer: bool):
    stop_event = threading.Event()

    def writer_loop():
        conn = sqlite3.connect(str(root / "data" / "app.db"), timeout=5.0)
        conn.execute("PRAGMA journal_mode=WAL;")
        conn.execute("CREATE TABLE IF NOT EXISTS heartbeat(id INTEGER PRIMARY KEY, ts REAL)")
        i = 0
        while not stop_event.is_set():
            i += 1
            conn.execute("INSERT OR REPLACE INTO heartbeat(id, ts) VALUES(1, ?)", (time.time(),))
            conn.commit()
            time.sleep(0.2)
        conn.close()

    if wal_writer:
        threading.Thread(target=writer_loop, daemon=True).start()

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path != "/healthz":
                self.send_response(404)
                self.end_headers()
                return
            try:
                conn = sqlite3.connect(str(root / "data" / "app.db"))
                count = conn.execute("SELECT COUNT(*) FROM articles").fetchone()[0]
                conn.close()
                payload = json.dumps({"status": "ok", "articles": count}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(payload)
            except Exception as exc:
                self.send_response(500)
                self.end_headers()
                self.wfile.write(str(exc).encode())

        def log_message(self, format, *args):
            return

    server = HTTPServer(("127.0.0.1", port), Handler)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        stop_event.set()
        server.server_close()


def main():
    parser = argparse.ArgumentParser(description="Duobei P0 site fixture tool")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_gen = sub.add_parser("generate")
    p_gen.add_argument("--root", required=True)
    p_gen.add_argument("--state", choices=["b1", "b2", "b3"], required=True)
    p_gen.add_argument("--manifest", required=True)

    p_ver = sub.add_parser("verify")
    p_ver.add_argument("--root", required=True)
    p_ver.add_argument("--manifest", required=True)

    p_srv = sub.add_parser("serve")
    p_srv.add_argument("--root", required=True)
    p_srv.add_argument("--port", type=int, default=18081)
    p_srv.add_argument("--wal-writer", action="store_true")

    args = parser.parse_args()
    if args.cmd == "generate":
        root = Path(args.root)
        apply_state(root, args.state)
        manifest = generate_manifest(root, args.state)
        Path(args.manifest).parent.mkdir(parents=True, exist_ok=True)
        Path(args.manifest).write_text(json.dumps(manifest, ensure_ascii=False, indent=2), encoding="utf-8")
        print(f"Generated {args.state} at {root} -> {args.manifest}")
    elif args.cmd == "verify":
        verify_restored(Path(args.root), Path(args.manifest))
    elif args.cmd == "serve":
        serve_health(Path(args.root), args.port, args.wal_writer)


if __name__ == "__main__":
    main()
