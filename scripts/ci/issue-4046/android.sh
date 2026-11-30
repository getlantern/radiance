#!/usr/bin/env bash
set -eu -o pipefail

# Each suite uses the same booted emulator. Report all failures in one CI run.
status=0
bash scripts/ci/issue-4046/run-private-space.sh "$RUNNER_TEMP/vpn.test" || status=1

remote=/data/local/tmp/radiance-vpn
adb shell "mkdir -p $remote/tmp"
adb push "$RUNNER_TEMP/vpn.test" "$RUNNER_TEMP/libc++_shared.so" "$remote/"
adb shell "cd $remote && chmod 755 vpn.test && TMPDIR=$remote/tmp LD_LIBRARY_PATH=$remote ./vpn.test -test.v -test.timeout 5m -test.run '^Test(LocalProxy|BypassUDPFollowsProxy)'" || status=1
adb shell "rm -rf $remote"

cases='EndpointsFollowTunnelOwnership|PacketConnFindsUnannouncedProxy|UnpublishedEndpointUsesDirectSockets|PublishedEndpointHandshakeErrorsPropagate|StrategiesHandshakeThroughBypassProxy|StrategiesHandshakeOverDirectBypassDial|TCPListenAddrWithEphemeralPort'
TEST_FLAGS="-test.v -test.timeout 5m -test.run '^Test($cases)$'" \
    scripts/android-test.sh ./internal/localproxy ./bypass ./kindling/smart \
    github.com/sagernet/sing-box/protocol/mixed || status=1
exit "$status"
