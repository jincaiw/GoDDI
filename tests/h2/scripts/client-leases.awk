# H2-017. Input is one udhcpc result file for each parallel client.
# A repeated address or a lease outside the configured pool is a failure.
# Missing clients cannot prove that all four transactions completed.
$1 == "lease" && $2 == "of" {
  if (NF != 3 || $3 !~ /^10\.77\.3\.(1[0-9][0-9]|2[0-3][0-9]|240)$/) {
    invalid++
    next
  }
  if (!seen[$3]++) distinct++
  else duplicates++
  if (!reported[FILENAME]++) clients++
  else extra++
}
END {
  if (invalid || duplicates || extra || !distinct) verdict = "FAIL"
  else if (failed || clients != 4) verdict = "NOT_VERIFIED"
  else verdict = "PASS"
  printf "%s %d %d %d %d %d\n", verdict, clients, distinct, duplicates, invalid, extra
}
