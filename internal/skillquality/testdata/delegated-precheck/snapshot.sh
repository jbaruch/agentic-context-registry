#!/bin/bash
set -euo pipefail
printf 'Distinct labels: '
printf '%s\n' "$@" | sort -u | wc -l
printf 'Duplicate labels:\n'
printf '%s\n' "$@" | sort | uniq -d
