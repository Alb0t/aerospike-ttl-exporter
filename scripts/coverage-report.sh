#!/usr/bin/env bash
# Inside the Go container.
set -euo pipefail
dirs=$(printf '%s,' "$1"/*/)
go tool covdata textfmt -i="${dirs%,}" -o="$1/live.out"
# Use the ordinary production build as the denominator. The test-only scan
# barrier is compiled into the E2E exporter but never ships.
awk '
  /^mode:/ { next }
  NR == FNR {
    block[++n] = $1
    size[$1] = $2
    unit[$1] = $3
    next
  }
  /\/scan_barrier_e2e.go:/ { next }
  !($1 in size) || size[$1] != $2 { print "Unexpected coverage block", $1; exit 1 }
  { live[$1] += $3 }
  END {
    print "mode: atomic" > "coverage/combined.out"
    print "mode: atomic" > "coverage/live.out"
    for (i=1; i<=n; i++) {
      k = block[i]
      if (!(k in live)) { print "Missing coverage block", k; exit 1 }
      print k, size[k], live[k] > "coverage/live.out"
      print k, size[k], unit[k]+live[k] > "coverage/combined.out"
    }
  }
' coverage/unit.out "$1/live.out"
go tool cover -html=coverage/combined.out -o coverage/index.html
for kind in unit live combined; do
  awk -v kind="$kind" '
    NR > 1 { total += $2; if ($3 > 0) covered += $2 }
    END {
      printf "%s coverage %.2f%% (%d/%d statements)\n", kind, 100*covered/total, covered, total
      if (kind == "combined" && 100*covered < 90*total) {
        print "Combined coverage is below 90%"; exit 1
      }
    }
  ' "coverage/$kind.out"
done
