import sqlite3, json

conn = sqlite3.connect("file:/www/server/panel/data/default.db?mode=ro", uri=True)
conn.row_factory = sqlite3.Row
cur = conn.cursor()
cur.execute("select name from sqlite_master where type='table'")
tables = [r[0] for r in cur.fetchall()]
print("tables:", tables)

for t in tables:
    low = t.lower()
    if "project" in low or "go" in low or "supervisor" in low or "service" in low:
        try:
            cur.execute("select * from %s" % t)
            rows = [dict(r) for r in cur.fetchall()]
        except Exception as e:
            print("skip", t, e)
            continue
        print("\n### table %s (%d rows) cols=%s" % (t, len(rows), list(rows[0].keys()) if rows else []))
        for r in rows:
            blob = json.dumps(r, ensure_ascii=False)
            if "hasd" in blob or "cupbearer" in blob:
                print(json.dumps(r, ensure_ascii=False, indent=1)[:1400])
