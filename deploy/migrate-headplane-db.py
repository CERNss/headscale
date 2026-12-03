#!/usr/bin/env python3
"""Migrate a stock headplane hp_persist.db to headscale-plane identity.

- Linked rows (headscale_user_id set): sub becomes "hs:<headscale_user_id>",
  role is kept. These users keep their role on first headscale-plane login.
- Unlinked rows: deleted. Owners among them must be listed in
  proxy_auth.bootstrap_owners (by OIDC identity) to get owner back.
- OIDC sessions are deleted (everyone signs in again through headscale);
  API-key sessions are kept.

Usage: migrate-headplane-db.py <hp_persist.db> [--apply]
Without --apply it only prints the plan. Run it on a stopped headplane.
"""

import sqlite3
import sys


def main() -> int:
    if len(sys.argv) < 2:
        print(__doc__)
        return 2

    path, apply = sys.argv[1], "--apply" in sys.argv[2:]
    db = sqlite3.connect(path)
    rows = db.execute(
        "select id, sub, name, email, role, headscale_user_id from users"
    ).fetchall()

    keep, drop = [], []
    for row in rows:
        (keep if row[5] else drop).append(row)

    for _id, sub, name, email, role, hs in keep:
        print(f"KEEP   {name or email} role={role} sub {sub} -> hs:{hs}")
    for _id, sub, name, email, role, _ in drop:
        hint = "  (owner: add to bootstrap_owners)" if role == "owner" else ""
        print(f"DELETE {name or email} role={role} sub={sub} (never linked){hint}")

    sessions = db.execute(
        "select count(*) from auth_sessions where kind = 'oidc'"
    ).fetchone()[0]
    print(f"DELETE {sessions} oidc session(s)")

    if not apply:
        print("dry run; pass --apply to write")
        return 0

    with db:
        for _id, *_rest, hs in keep:
            db.execute("update users set sub = ? where id = ?", (f"hs:{hs}", _id))
        for row in drop:
            db.execute("delete from users where id = ?", (row[0],))
        db.execute("delete from auth_sessions where kind = 'oidc'")

    print("applied")
    return 0


if __name__ == "__main__":
    sys.exit(main())
