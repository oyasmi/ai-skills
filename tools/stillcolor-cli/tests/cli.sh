#!/bin/sh
set -eu

cli=$1
tmp=$(mktemp -d)
watch_pid=
cleanup() {
    if [ -n "$watch_pid" ]; then
        kill "$watch_pid" 2>/dev/null || :
        wait "$watch_pid" 2>/dev/null || :
    fi
    rm -rf "$tmp"
}
trap cleanup EXIT

export HOME="$tmp/user with spaces"
export FAKE_DISPLAY="$tmp/display"
unset FAKE_DISPLAY_FAIL
mkdir "$HOME"
printf 'on\n' > "$FAKE_DISPLAY"
settings="$HOME/Library/Application Support/stillcolor-cli/dithering"

expect_exit() {
    expected=$1
    shift
    code=0
    "$@" > "$tmp/out" 2> "$tmp/err" || code=$?
    if [ "$code" -ne "$expected" ]; then
        printf 'Expected exit %s, got %s from %s\n' "$expected" "$code" "$*" >&2
        cat "$tmp/out" "$tmp/err" >&2
        exit 1
    fi
}

wait_for_log() {
    attempts=0
    until grep -qx "$1" "$tmp/watch.log"; do
        if [ "$attempts" -ge 100 ]; then
            cat "$tmp/watch.log" >&2
            exit 1
        fi
        attempts=$((attempts + 1))
        sleep 0.05
    done
}

expect_exit 0 "$cli" --help
expect_exit 2 "$cli" toggle
expect_exit 2 "$cli" set off
expect_exit 2 "$cli" watch extra
expect_exit 0 "$cli" status
grep -qx 'Dithering policy: off' "$tmp/out"
grep -qx 'fake enableDither=on' "$tmp/out"
test "$(cat "$FAKE_DISPLAY")" = on

expect_exit 0 "$cli" apply
test "$(cat "$FAKE_DISPLAY")" = off
test ! -e "$settings"
expect_exit 0 "$cli" on
test "$(cat "$settings")" = on
test "$(cat "$FAKE_DISPLAY")" = on
ln "$settings" "$tmp/saved-on"
expect_exit 0 "$cli" on
test "$settings" -ef "$tmp/saved-on"
printf 'off\n' > "$FAKE_DISPLAY"
expect_exit 0 "$cli" on
test "$settings" -ef "$tmp/saved-on"
test "$(cat "$FAKE_DISPLAY")" = on

expect_exit 1 env FAKE_DISPLAY_FAIL=1 "$cli" off
grep -qx 'simulated display failure' "$tmp/err"
test "$(cat "$settings")" = off
test "$(cat "$FAKE_DISPLAY")" = on
ln "$settings" "$tmp/saved-off"
expect_exit 0 "$cli" off
test "$settings" -ef "$tmp/saved-off"
test "$(cat "$FAKE_DISPLAY")" = off
expect_exit 0 "$cli" off
test "$settings" -ef "$tmp/saved-off"
printf 'on\n' > "$FAKE_DISPLAY"

"$cli" watch > "$tmp/watch.log" 2>&1 &
watch_pid=$!
wait_for_log ready
test "$(cat "$FAKE_DISPLAY")" = off
expect_exit 0 "$cli" on
printf 'off\n' > "$FAKE_DISPLAY"
kill -USR1 "$watch_pid"
wait_for_log reconciled
test "$(cat "$FAKE_DISPLAY")" = on
kill -TERM "$watch_pid"
wait "$watch_pid"
watch_pid=
test "$(cat "$FAKE_DISPLAY")" = on

printf 'off\nextra\n' > "$settings"
expect_exit 1 "$cli" apply
test "$(cat "$FAKE_DISPLAY")" = on
expect_exit 0 "$cli" off
test "$(cat "$settings")" = off
test "$(cat "$FAKE_DISPLAY")" = off

# Reject a HOME that is not an absolute directory, without touching the saved policy.
settings_before=$(cat "$settings")
display_before=$(cat "$FAKE_DISPLAY")
expect_exit 1 env HOME=relative "$cli" status
grep -q 'open settings directory' "$tmp/err"
expect_exit 1 env HOME= "$cli" status
expect_exit 1 env -u HOME "$cli" status
printf 'x' > "$tmp/not-a-home"
expect_exit 1 env HOME="$tmp/not-a-home" "$cli" status
test "$(cat "$settings")" = "$settings_before"
test "$(cat "$FAKE_DISPLAY")" = "$display_before"

# Only the exact records "on\n" and "off\n" are a policy. Recovery rewrites the file.
printf 'on' > "$settings"
expect_exit 1 "$cli" apply
grep -q 'read dithering policy' "$tmp/err"
test "$(cat "$FAKE_DISPLAY")" = "$display_before"
printf 'ON\n' > "$settings"
expect_exit 1 "$cli" status
: > "$settings"
expect_exit 1 "$cli" apply
expect_exit 0 "$cli" off
test "$(cat "$settings")" = off
test "$(cat "$FAKE_DISPLAY")" = off

# renameat must replace a symlinked policy, not write through it.
printf 'SECRET\n' > "$tmp/secret"
rm -f "$settings"
ln -s "$tmp/secret" "$settings"
expect_exit 0 "$cli" off
test "$(cat "$tmp/secret")" = SECRET
test ! -L "$settings"
test "$(cat "$settings")" = off
test "$(cat "$FAKE_DISPLAY")" = off

lock="$HOME/Library/Application Support/stillcolor-cli/lock"
rm -f "$lock"
ln -s "$tmp/secret" "$lock"
expect_exit 1 "$cli" on
grep -q 'lock settings' "$tmp/err"
test "$(cat "$settings")" = off
test "$(cat "$FAKE_DISPLAY")" = off
test "$(cat "$tmp/secret")" = SECRET
rm -f "$lock"

rm -rf "$HOME/Library"
printf 'x' > "$HOME/Library"
expect_exit 1 "$cli" status
grep -q 'open settings directory' "$tmp/err"

printf 'CLI tests passed\n'
