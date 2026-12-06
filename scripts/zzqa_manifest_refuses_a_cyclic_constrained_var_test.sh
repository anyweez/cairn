#!/usr/bin/env bash
# qa: a build-constrained file that does not type-check crashes cairn-manifest
# with a stack overflow instead of being refused. The constrained-file scan
# follows a var's method-call initializer through receiverType/funcResult; a
# var whose initializer calls a method on itself (an initialization cycle, which
# the file's build tag keeps out of the default build) makes that walk recurse
# forever. The tool should refuse the file it cannot read, naming the file and
# its constraint, the way it refuses any other unreadable constrained file.
#
# Passes once the run exits non-zero with an error and no stack overflow.
set -euo pipefail

cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

go -C cmd/cairn-manifest build -o "$work/cairn-manifest" .

module=$work/module
mkdir -p "$module"
cat >"$module/go.mod" <<'EOF'
module example.com/cyclic

go 1.26.0
EOF
cat >"$module/base.go" <<'EOF'
package cyclic

type T struct{}
EOF
cat >"$module/tagged.go" <<'EOF'
//go:build cairnqa

package cyclic

func (t T) A() T { return t }

var X = X.A()
EOF

set +e
out=$(timeout 30 "$work/cairn-manifest" -dir "$module" -o - 2>&1)
code=$?
set -e

if printf '%s\n' "$out" | grep -q 'fatal error: stack overflow'; then
	echo "FAIL: the tool crashed with a stack overflow instead of refusing the constrained file" >&2
	exit 1
fi
if [ "$code" -eq 124 ]; then
	echo "FAIL: the run did not finish, so the constrained file was neither read nor refused" >&2
	exit 1
fi
if [ "$code" -eq 0 ]; then
	echo "FAIL: the tool exited 0 after a build-constrained file it cannot read" >&2
	exit 1
fi
if ! printf '%s\n' "$out" | grep -q 'tagged.go'; then
	echo "FAIL: the refusal does not name the file it could not read" >&2
	printf '%s\n' "$out" >&2
	exit 1
fi
echo "ok: the unreadable constrained file was refused without crashing"
