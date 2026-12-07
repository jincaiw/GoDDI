# sqlscan

A one-command static guard against the deadlock class this repository hit twice:
a query issued from inside a `for rows.Next()` loop.

The store runs SQLite on a **single connection**. A query that starts while an
outer cursor still holds that connection waits forever — no error, no timeout.
In the authorisation path that looked like the whole API wedging.

Run it from the repository root:

    go run ./tools/sqlscan ./internal ./cmd ./pkg

It prints one line per finding and exits 0 either way; a non-empty output is a
defect to fix, not a warning to accept.
