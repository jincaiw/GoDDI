# Shared by the browser and H2 runners. A nonzero exit or a positive
# error count must fail the suite even when it printed no FAIL line.
/^PASS/ { passed++ }
/^errors( total)?:[[:space:]]+[0-9]+[[:space:]]*$/ { errors += $NF }
/^CRUD PASS=[0-9]+ FAIL=[0-9]+$/ {
    split($3, counts, "=")
    reported = counts[2] + 0
    next
}
# A DNS response code such as SERVFAIL is not a failed assertion.
/(^|[^[:alpha:]])FAIL/ { failed++ }
END {
    if (reported > failed) failed = reported
    if (!failed && (exit_code != 0 || errors > 0)) failed = 1
    print passed + 0, failed + 0, errors + 0
}
