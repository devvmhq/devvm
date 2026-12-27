#!/bin/bash
# The jobs the range BASE..HEAD needs, one a line, from testdata/test-inputs.txt (contributing/tests.md, Which jobs a change runs).
# It reads commits alone: a change that isn't committed yet runs nothing, so commit it first.
#   scripts/changed.sh BASE
cd "$(dirname "${BASH_SOURCE[0]}")/.." && exec go run ./internal/testcheck changed "$@"
