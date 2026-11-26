#!/usr/bin/env bash
# Copyright 2026 The Sigstore Authors.
# SPDX-License-Identifier: Apache-2.0

# Exercise the real Make recipes without a cluster, downloads or Go compilation.
set -euo pipefail

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
test_dir=$(mktemp -d)
trap 'rm -rf "$test_dir"' EXIT
export PARTITION_TEST_DIR="$test_dir" PARTITION_TEST_REPO="$repo_dir"
export PARTITION_TEST_MAKE
PARTITION_TEST_MAKE=$(command -v make)
mkdir "$test_dir/bin"

cat > "$test_dir/bin/make" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
exec "$PARTITION_TEST_MAKE" -C "$PARTITION_TEST_REPO" \
    -o manifests -o generate -o fmt -o vet -o kustomize "$@"
EOF

cat > "$test_dir/bin/stub" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
phase=
case "$(basename "$0")" in
    go)
        if [[ "$1" == env ]]; then
            printf '%s\n' "$PARTITION_TEST_DIR/bin"
            exit 0
        fi
        [[ "$1" == test && " $* " == *" -count=1 "* ]]
        for argument in "$@"; do
            case "$argument" in -tags=*) phase=${argument#-tags=} ;; esac
        done
        case "$phase" in integration|ha|upgrade) ;; *) exit 9 ;; esac
        ;;
    kustomize)
        [[ "$*" == 'build config/overlays/production' ]]
        printf 'apiVersion: v1\nkind: List\nitems: []\n'
        exit 0
        ;;
    kubectl)
        case "$1" in
            delete)
                [[ " $* " == *" --timeout=120s "* && " $* " == *" -f - "* ]]
                cat > /dev/null
                phase=undeploy
                ;;
            label)
                if mkdir "$PARTITION_TEST_DIR/namespaces" 2>/dev/null; then
                    phase=namespaces
                else
                    exit 0
                fi
                ;;
            create) exit 0 ;;
            *) exit 9 ;;
        esac
        ;;
    *) exit 9 ;;
esac
mkdir "$PARTITION_TEST_DIR/active" # Reject overlapping phases under make -j.
trap 'rmdir "$PARTITION_TEST_DIR/active"' EXIT
printf '%s\n' "$phase" >> "$PARTITION_TEST_DIR/actual"
if [[ "$PARTITION_TEST_FAILURE" == "$phase" ]]; then exit 7; fi
EOF

chmod +x "$test_dir/bin/make" "$test_dir/bin/stub"
for tool in go kubectl kustomize; do
    ln -s stub "$test_dir/bin/$tool"
done
export PATH="$test_dir/bin:$PATH"

phases=(integration ha undeploy namespaces upgrade)
for failure in none "${phases[@]}"; do
    export PARTITION_TEST_FAILURE="$failure"
    : > "$test_dir/actual"
    : > "$test_dir/expected"
    rmdir "$test_dir/namespaces" 2>/dev/null || true
    result=0
    "$test_dir/bin/make" -j4 test-e2e \
        MAKE="$test_dir/bin/make" \
        KUBECTL="$test_dir/bin/kubectl" KUSTOMIZE="$test_dir/bin/kustomize" \
        > "$test_dir/output" 2>&1 || result=$?
    if { [[ "$failure" == none ]] && (( result != 0 )); } || \
       { [[ "$failure" != none ]] && (( result == 0 )); }; then
        cat "$test_dir/output"
        printf 'Unexpected exit status %s for failure=%s\n' "$result" "$failure" >&2
        exit 1
    fi
    for phase in "${phases[@]}"; do
        printf '%s\n' "$phase" >> "$test_dir/expected"
        if [[ "$phase" == "$failure" ]]; then break; fi
    done
    if ! diff -u "$test_dir/expected" "$test_dir/actual"; then
        cat "$test_dir/output"
        exit 1
    fi
    printf 'PASS: partition order and failure=%s\n' "$failure"
done
