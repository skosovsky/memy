#!/usr/bin/env bash
set -euo pipefail
# Arrange a disposable module outside the package inventory.
config="$PWD/.golangci.yml"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
go mod init example.org/enum
cat >enum.go <<'GO'
package enum

type State int

const (
	Open State = iota
	Closed
)

var Names = map[State]string{Open: "open"}

func Name(state State) string {
	switch state {
	case Open:
		return "open"
	}
	return ""
}
GO
# Act. Only the configured exhaustive rule should reject this program.
code=0
golangci-lint run -c "$config" --enable-only=exhaustive ./... >result 2>&1 || code=$?
# Assert both diagnostics, including the omitted constant.
cat result
test "$code" = 1
grep -Ei 'switch.*Closed.*\(exhaustive\)' result
grep -Ei 'map.*Closed.*\(exhaustive\)' result
