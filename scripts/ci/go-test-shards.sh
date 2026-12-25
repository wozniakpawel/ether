# shellcheck shell=bash
# Source after checks.sh. run_go_test_shard runs the go test invocations
# go-test-shards.txt lists for one shard of the Go job.

go_test_shards_table="$(dirname "${BASH_SOURCE[0]}")/go-test-shards.txt"

# run_go_test_shard OS SHARD runs each invocation of SHARD on OS through
# run_ci_check, with -race on linux unless the row opts out. It fails when the table has no such
# shard, or only a custom one the workflow runs itself.
run_go_test_shard() {
    local os=$1 shard=$2 line found=0
    local -a rows fields command packages
    # Read the whole table first: a test must not read the rest of it from
    # its standard input. No mapfile: macOS runners run bash 3.2.
    rows=()
    while IFS= read -r line || [[ -n $line ]]; do
        rows+=("$line")
    done < "$go_test_shards_table"
    for line in "${rows[@]}"; do
        read -ra fields <<< "$line"
        if (( ${#fields[@]} == 0 )) || [[ ${fields[0]} == \#* ]]; then
            continue
        fi
        if [[ ${fields[0]} != "$os" || ${fields[1]} != "$shard" || ${fields[5]:-} == custom ]]; then
            continue
        fi
        if (( ${#fields[@]} != 5 )) && ! { (( ${#fields[@]} == 6 )) && [[ $os == linux && ${fields[5]} == no-race ]]; }; then
            printf '::error::%s: expected five fields and an optional Linux no-race flag: %s\n' "$go_test_shards_table" "$line" >&2
            return 1
        fi
        found=1
        command=(go test)
        if [[ $os == linux && ${fields[5]:-} != no-race ]]; then
            command+=(-race)
        fi
        command+=(-timeout "${GO_TEST_LIMIT:?the one limit against hanging, set in ci.yml}")
        if [[ ${fields[3]} != - ]]; then
            command+=(-run "${fields[3]}")
        fi
        if [[ ${fields[4]} != - ]]; then
            command+=(-skip "${fields[4]}")
        fi
        IFS=, read -ra packages <<< "${fields[2]}"
        run_ci_check "${command[@]}" "${packages[@]}"
    done
    if (( ! found )); then
        printf '::error::%s has no %s shard %s\n' "$go_test_shards_table" "$os" "$shard" >&2
        return 1
    fi
}
