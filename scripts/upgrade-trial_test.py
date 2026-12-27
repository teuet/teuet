"""Run with python3 scripts/upgrade-trial_test.py from the repository root."""

import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile

with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    binary = root / "teuet"
    home = root / "source"
    ledger = home / "ledger.sqlite"
    go = os.environ.get("GO", "go")
    subprocess.run(
        [go, "build", "-trimpath", "-buildvcs=false", "-o", binary, "./cmd/teuet"],
        env={**os.environ, "CGO_ENABLED": "0"}, check=True,
    )
    subprocess.run([binary, "--home", home, "init", "--owner", "alice"], check=True)
    with sqlite3.connect(ledger) as writer:
        writer.execute("PRAGMA wal_autocheckpoint=0")
        main = ledger.read_bytes()
        writer.execute("CREATE TABLE trial_probe (value INTEGER)")
        writer.execute("INSERT INTO trial_probe VALUES (1)")
        writer.commit()
        tables = writer.execute(
            "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'"
        ).fetchall()
        total = sum(writer.execute(f'SELECT count(*) FROM "{name}"').fetchone()[0] for name, in tables)
        wal = ledger.with_suffix(".sqlite-wal")
        frames = wal.read_bytes()

        scratch = root / "trial"
        scratch.mkdir()
        result = subprocess.run(
            ["scripts/upgrade-trial.sh", "HEAD", ledger],
            env={**os.environ, "TMPDIR": str(scratch), "HOLD": "0", "GO": go},
            check=True, capture_output=True, text=True,
        )
        assert f"rows in all {total} ->" in result.stdout, result.stdout
        assert ledger.read_bytes() == main and wal.read_bytes() == frames
        assert not list(scratch.iterdir())
