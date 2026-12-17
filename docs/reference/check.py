"""Validate the design examples, Markdown and task references. No network or disk DB."""
import json
import re
import sqlite3
from graphlib import TopologicalSorter
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def read(path):
    return path.read_text(encoding="utf-8-sig")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def documents():
    paths = [ROOT.parent / "ROADMAP.md", *ROOT.glob("*.md")]
    for path in paths:
        doc = read(path)
        for link in re.findall(r"\]\(([^)\s]+)\)", doc):
            if link.startswith(("https://", "http://")):
                continue
            rel, _, anchor = link.partition("#")
            target = path.parent / rel if rel else path
            require(target.is_file(), f"{path.name}: missing {link}")
            if anchor:
                require(f'id="{anchor}"' in read(target), f"missing {link}")
        parts = doc.split(chr(96) * 3)
        require(len(parts) % 2 == 1, f"{path.name}: fence")
        for block in parts[1::2]:
            if block.startswith("json\n"):
                json.loads(block[5:])
        columns = 0
        for line in doc.splitlines():
            if not line.startswith("|"):
                columns = 0
                continue
            width = line.count("|")
            require(columns in (0, width), f"{path.name}: {line}")
            columns = width

    tasks = read(ROOT / "TASKS.md")
    tests = set(re.findall(r"^\| (V\d+) \|", read(ROOT / "07-operations.md"), re.M))
    deps = {}
    for section in re.split(r"^- \[[ xX]\] ", tasks, flags=re.M)[1:]:
        header, detail = section.splitlines()[:2]
        key = re.search(r"\*\*(\d+\.\d+)", header).group(1)
        require(key not in deps and f'id="t{key.replace(".", "-")}"' in header, key)
        deps[key] = set(re.findall(r"\[(\d+\.\d+)\]", detail))
        require(all(x in tests for x in re.findall(r"V\d+", detail)), detail)
    require(set(TopologicalSorter(deps).static_order()) == set(deps), "unknown prerequisite")
    require(set(re.findall(r"\bV\d+\b", tasks)) == tests, "case coverage")
    require(f"共 {len(deps)} 项" in tasks, "task count")
    print(f"Markdown: {len(paths)} files, {len(deps)} tasks, {len(tests)} test IDs")


def expect_integrity_error(db, sql):
    try:
        db.execute(sql)
    except sqlite3.IntegrityError:
        return
    raise ValueError("expected constraint failure: " + sql)


def validate_model():
    flow = json.loads(read(ROOT / "reference/flow.json"))
    graph = {step["id"]: step["requires"] for step in flow["steps"]}
    require(len(graph) == len(flow["steps"]), "duplicate step")
    require(set(TopologicalSorter(graph).static_order()) == set(graph), "unknown dependency")
    db = sqlite3.connect(":memory:")
    db.executescript(read(ROOT / "reference/core.sql"))
    require(db.execute("PRAGMA foreign_keys").fetchone() == (1,), "FK disabled")
    db.execute("INSERT INTO users(id,login,password_hash) VALUES('u','admin','demo')")
    for node in ("A", "B"):
        db.execute("INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) "
                   "VALUES(?,'u',?,?,'{}')", (node, node, node.encode()))
    db.execute("INSERT INTO endpoints(id,owner_id,kind,config_json) VALUES('e','u','test','{}')")
    for repo in ("repoB", "repoC", "repoD"):
        db.execute("INSERT INTO repositories(id,endpoint_id,locator,physical_key,origin) "
                   "VALUES(?,'e',?,?,'imported')", (repo, repo, repo))
    require(db.execute("SELECT sum(can_write+can_maintain) FROM repositories").fetchone()
            == (0,), "new import should be read only")
    db.execute("INSERT INTO flows(id,owner_id,name) VALUES('f','u',?)", (flow["name"],))
    db.execute("INSERT INTO flow_versions VALUES('f',1,'fixture',0,'u')")
    db.execute("UPDATE flows SET active_rev=1")
    for step in flow["steps"]:
        args = (step["id"], step["op"], step["runnerId"], step.get("sourceId"),
                step.get("targetId"), json.dumps(step.get("config", {})))
        db.execute("INSERT INTO flow_steps VALUES('f',1,?,?,?,?,?,?)", args)
        db.execute("INSERT INTO step_schedules VALUES('f',1,?,?,NULL,NULL)",
                   (step["id"], json.dumps(step["schedule"])))
    for step, parents in graph.items():
        for parent in parents:
            db.execute("INSERT INTO step_dependencies VALUES('f',1,?,?)", (step, parent))
    db.execute("INSERT INTO flow_runs VALUES('run','f',1,'window','running',0,NULL)")
    db.execute("INSERT INTO step_runs VALUES('sr','run','f',1,'weekly','running',0,NULL)")
    db.execute("INSERT INTO attempts VALUES('a','sr',1,'B',1,90000,0,'unknown',NULL)")
    db.execute("INSERT INTO events VALUES(1,'a',1,'progress','{}',1,NULL)")
    for n in (1, 2):
        db.execute("INSERT INTO batches VALUES(?,'f',NULL,?,1,'imported')", (f"b{n}", n))
        db.execute("INSERT INTO replicas VALUES(?,?,'repoB','restic',?,NULL,NULL,'verified')",
                   (f"r{n}", f"b{n}", f"s{n}"))
    db.execute("INSERT INTO step_inputs VALUES('sr','b1','r1')")
    db.execute("INSERT INTO deliveries VALUES('f',1,'weekly','repoD','b1','pending',NULL,1)")
    negatives = [
        "INSERT INTO step_dependencies VALUES('f',1,'weekly','weekly')",
        "INSERT INTO step_dependencies VALUES('f',1,'weekly','missing')",
        "INSERT INTO step_inputs VALUES('sr','b2','r1')",
        "UPDATE deliveries SET output_id='r1'",
        "INSERT INTO events VALUES(2,'a',1,'progress','{}',1,NULL)",
        "INSERT INTO attempts VALUES('a2','sr',2,'B',2,99000,0,'offered',NULL)",
        "INSERT INTO flow_runs VALUES('run2','f',1,'window','running',0,NULL)",
        "INSERT INTO deliveries VALUES('f',1,'weekly','repoD','b1','pending',NULL,1)"
    ]
    for sql in negatives:
        expect_integrity_error(db, sql)
    db.commit()
    require(not db.execute("PRAGMA foreign_key_check").fetchall(), "FK failure")
    require(db.execute("PRAGMA integrity_check").fetchone() == ("ok",), "integrity")
    print(f"SQLite {sqlite3.sqlite_version}: {len(graph)} steps, {len(negatives)} negative cases OK")
    db.close()


if __name__ == "__main__":
    documents()
    validate_model()
