#!/bin/bash
# The commit this run's checks compare HEAD with, printed as one SHA (contributing/tests.md, Which jobs a change runs).
cd "$(dirname "${BASH_SOURCE[0]}")/.." && exec go run ./internal/testcheck base "$@"
