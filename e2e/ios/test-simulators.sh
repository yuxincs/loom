#!/bin/bash
# Run via cargo e2e --ios. Only fresh simulators are eligible.
set -euo pipefail
root=${1:?Run cargo e2e --ios}
[[ -f "$root/.test-only" ]] || exit 1
marker="$root/simulator.id"

# The Rust supervisor also invokes this after an interruption that bypasses EXIT.
cleanup() {
    [[ -s "$marker" ]] || return 0
    local id
    id=$(<"$marker")
    [[ "$id" =~ ^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$ ]] || exit 1
    xcrun simctl shutdown "$id" >/dev/null 2>&1 || true
    xcrun simctl delete "$id"
    : > "$marker"
}

if [[ ${2:-} == --cleanup ]]; then
    cleanup
    exit 0
fi
[[ "$TEST_RUNNER_LOOM_TEST_URL" =~ ^https://127\.0\.0\.1:[0-9]+$ && -n "$TEST_RUNNER_LOOM_TEST_TOKEN" ]] || exit 1
: "${TEST_RUNNER_LOOM_TEST_PLAN:?Missing shared scenario plan}"
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

for type in iPhone-17-Pro iPad-Air-11-inch-M3; do
    echo "Testing Loom on $type"
    # Omitting the runtime picks the newest installed version compatible with this device.
    xcrun simctl create "Loom $type $$" "com.apple.CoreSimulator.SimDeviceType.$type" > "$marker"
    id=$(<"$marker")
    if ! xcrun simctl bootstatus "$id" -b > "$root/boot.log"; then
        tail -n 12 "$root/boot.log"
        exit 1
    fi
    xcrun simctl keychain "$id" add-root-cert "$root/library/root.cer"
    xcrun simctl addmedia "$id" "$root/scan.png"
    if ! xcodebuild -quiet test -project ios/Loom.xcodeproj -scheme Loom \
        -derivedDataPath "$root/DerivedData" -resultBundlePath "$root/$type.xcresult" \
        -destination "platform=iOS Simulator,id=$id" -parallel-testing-enabled NO; then
        if [[ -d "$root/$type.xcresult" ]]; then
            xcrun xcresulttool get test-results summary --path "$root/$type.xcresult" | grep '"failureText"' || true
        fi
        exit 1
    fi
    # A test target with no discovered tests can still return success.
    if ! xcrun xcresulttool get test-results tests --path "$root/$type.xcresult" | grep -F 'testSharedScenarios' >/dev/null; then
        echo "Shared Loom scenarios missing from $type test results" >&2
        exit 1
    fi
    echo "Loom UI checks passed on $type"
    cleanup
done
