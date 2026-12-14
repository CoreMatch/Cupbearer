import sqlite3, json, sys

pat = sys.argv[1] if len(sys.argv) > 1 else "hasd"
db = sys.argv[2] if len(sys.argv) > 2 else "/www/server/panel/data/default.db"
conn = sqlite3.connect("file:%s?mode=ro" % db, uri=True)
cur = conn.cursor()
cur.execute("select name from sqlite_master where type='table'")
tables = [r[0] for r in cur.fetchall()]
for t in tables:
    try:
        cur.execute("select * from pragma_table_info('%s')" % t)
        cols = [r[1] for r in cur.fetchall()]
    except Exception:
        continue
    try:
        cur.execute("select count(*) from %s" % t)
        n = cur.fetchone()[0]
    except Exception:
        continue
    if not n:
        continue
    hits = []
    for c in cols:
        try:
            cur.execute("select rowid, %s from %s where cast(%s as text) like ?" % (c, t, c),
                        ("%" + pat + "%",))
            for row in cur.fetchall():
                hits.append((c, row[0], str(row[1])[:300]))
        except Exception:
            pass
    if hits:
        print("### %s cols=%s" % (t, cols))
        for c, rid, v in hits:
            print("   [%s] rowid=%s -> %s" % (c, rid, v))
