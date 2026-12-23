#!/usr/bin/env bash
set -euo pipefail

# Producer-only test for check.sh; exclude keeps it out of the package.
bash "$(dirname "$0")/../check.sh"
