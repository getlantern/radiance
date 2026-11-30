#!/usr/bin/env bash
# Run against a booted, disposable Android 15+ x86_64 emulator.
set -euo pipefail

binary=$(realpath "$1")
script_dir=$(cd "$(dirname "$0")" && pwd)
sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:?missing Android SDK}}
build_tools=$sdk/build-tools/35.0.0
package=org.getlantern.ci.profiles
tmp=$(mktemp -d)
profile=
installed=
declare -a children=()

cleanup() {
    local result=$?
    set +e
    for pid in "${children[@]}"; do kill "$pid" 2>/dev/null; done
    if (( result != 0 )); then
        for log in "$tmp"/*.log; do
            if [[ -f "$log" ]]; then echo "=== $(basename "$log") ==="; cat "$log"; fi
        done
    fi
    if [[ -n "$installed" ]]; then adb uninstall "$package" || true; fi
    if [[ -n "$profile" ]]; then adb shell pm remove-user "$profile" || true; fi
    rm -rf "$tmp"
    exit "$result"
}
trap cleanup EXIT

sdk_level=$(adb shell getprop ro.build.version.sdk | tr -d '\r')
abi=$(adb shell getprop ro.product.cpu.abi | tr -d '\r')
[[ "$sdk_level" =~ ^[0-9]+$ ]] && (( sdk_level >= 35 )) && [[ "$abi" == x86_64 ]] || {
    echo "This test requires Android 15+ x86_64, got API $sdk_level ($abi)" >&2
    exit 1
}

# Install the PIE test executable as a native library so it runs from the
# package manager's executable, read-only native library directory.
"$build_tools/aapt2" link -I "$sdk/platforms/android-35/android.jar" \
    --manifest "$script_dir/AndroidManifest.xml" -o "$tmp/unsigned.apk"
mkdir -p "$tmp/lib/x86_64"
cp "$binary" "$tmp/lib/x86_64/libprofiletest.so"
if [[ -f "$(dirname "$binary")/libc++_shared.so" ]]; then
    cp "$(dirname "$binary")/libc++_shared.so" "$tmp/lib/x86_64/"
fi
(cd "$tmp" && zip -0q unsigned.apk lib/x86_64/*.so)
"$build_tools/zipalign" -f -P 16 4 "$tmp/unsigned.apk" "$tmp/aligned.apk"
keytool -genkeypair -keystore "$tmp/debug.jks" -storepass android -keypass android \
    -alias ci -keyalg RSA -keysize 2048 -validity 7 -dname "CN=Lantern CI"
"$build_tools/apksigner" sign --ks "$tmp/debug.jks" --ks-pass pass:android \
    --key-pass pass:android --out "$tmp/test.apk" "$tmp/aligned.apk"

created=$(adb shell pm create-user --profileOf 0 --user-type android.os.usertype.profile.PRIVATE Lantern4046 | tr -d '\r')
echo "$created"
[[ "$created" =~ ^Success:.*[[:space:]]([0-9]+)$ ]] || { echo "Private Space creation failed" >&2; exit 1; }
profile=${BASH_REMATCH[1]}
(( profile > 0 ))
adb shell am start-user -w "$profile"
adb install --user 0 "$tmp/test.apk"
installed=1
adb shell cmd package install-existing --user "$profile" "$package"

run_as() {
    local user_id=$1
    shift
    adb shell run-as "$package" --user "$user_id" "$@"
}
app_path=$(adb shell pm path --user 0 "$package" | tr -d '\r' | sed -n 's|^package:\(.*\)/base.apk$|\1|p')
[[ -n "$app_path" ]]
native_dir=$app_path/lib/x86_64
owner_uid=$(run_as 0 id -u | tr -d '\r')
private_uid=$(run_as "$profile" id -u | tr -d '\r')
[[ "$owner_uid" =~ ^[0-9]+$ && "$private_uid" =~ ^[0-9]+$ ]]
(( owner_uid >= 10000 && owner_uid < 100000 && private_uid == profile * 100000 + owner_uid ))
echo "Android API $sdk_level, owner app UID $owner_uid, private profile $profile app UID $private_uid"

declare -A user=( [owner]=0 [private]="$profile" )
declare -A uid=( [owner]="$owner_uid" [private]="$private_uid" )
declare -A data=( [owner]="/data/user/0/$package" [private]="/data/user/$profile/$package" )
declare -A pid control log

start_fixture() {
    local which=$1 round=$2 reserve=$3
    local dir="${data[$which]}/cache/lantern4046-$round"
    control[$which]=$dir
    log[$which]="$tmp/$round-$which.log"
    run_as "${user[$which]}" mkdir -p "$dir"
    run_as "${user[$which]}" env "TMPDIR=$dir" "LD_LIBRARY_PATH=$native_dir" "PATH=$native_dir:/system/bin" \
        "LANTERN_FIXTURE_DIR=$dir" "LANTERN_FIXTURE_PROFILE=$which" "LANTERN_FIXTURE_RESERVE=$reserve" \
        libprofiletest.so -test.v '-test.run=^TestAndroidPrivateSpaceFixture$' \
        >"${log[$which]}" 2>&1 &
    pid[$which]=$!
    children+=("$!")
}

wait_file() {
    local which=$1 file=$2
    for (( attempt=0; attempt<60; attempt++ )); do
        if run_as "${user[$which]}" test -f "${control[$which]}/$file"; then return 0; fi
        if ! kill -0 "${pid[$which]}" 2>/dev/null; then
            echo "$which fixture exited before $file" >&2
            return 1
        fi
        sleep 1
    done
    echo "$which fixture timed out waiting for $file" >&2
    return 1
}

signal_fixture() { run_as "${user[$1]}" touch "${control[$1]}/$2"; }

run_round() {
    local first=$1 second=$2
    local which got_uid bypass tunnel
    local -A ports=()
    start_fixture "$first" "$first-first" 1
    wait_file "$first" ready
    start_fixture "$second" "$first-first" 0
    wait_file "$second" ready

    for which in "$first" "$second"; do
        read -r got_uid bypass tunnel <<< "$(run_as "${user[$which]}" cat "${control[$which]}/ready" | tr -d '\r')"
        [[ "$got_uid" == "${uid[$which]}" ]]
        for port in "$bypass" "$tunnel"; do
            [[ "$port" =~ ^[0-9]+$ ]]
            (( port > 0 && port < 65536 && port != 14985 && port != 14986 ))
            [[ -z "${ports[$port]+present}" ]]
            ports[$port]=1
        done
        echo "$which UID $got_uid started bypass :$bypass and tunnel :$tunnel"
        signal_fixture "$which" concurrent
    done
    wait_file "$first" concurrent.ok
    wait_file "$second" concurrent.ok
    signal_fixture "$first" stop
    wait "${pid[$first]}"
    children=("${pid[$second]}")
    signal_fixture "$second" survived
    wait_file "$second" survived.ok
    signal_fixture "$second" stop
    wait "${pid[$second]}"
    children=()
    echo "Passed startup order $first then $second, concurrent proxy traffic and $second traffic after $first stopped"
}

run_round owner private
run_round private owner
