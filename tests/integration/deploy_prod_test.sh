#!/bin/sh
set -eu

repo=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
pipeline="$repo/deploy/deploy_prod.sh"
test_dir=$(mktemp -d)

cleanup() {
    rm -f -- "$test_dir/bin/docker" "$test_dir/bin/python" "$test_dir/commands" "$test_dir/deployment-ids" \
        "$test_dir/prod env" "$test_dir/prod lock" "$test_dir/lock-error"
    rmdir "$test_dir/tradingbot-prod.deploy.lock.d" 2>/dev/null || :
    rmdir -- "$test_dir/bin" "$test_dir" 2>/dev/null || :
}
trap cleanup 0

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

mkdir "$test_dir/bin"
export PIPELINE_TEST_COMMANDS="$test_dir/commands"
export PIPELINE_TEST_IDS="$test_dir/deployment-ids"
export PIPELINE_TEST_EXPLICIT_ENV="$test_dir/prod env"
export PIPELINE_TEST_CONFIG_LOCK="$test_dir/prod lock"
export PIPELINE_TEST_EXPECTED_LOCK=1111111111111111111111111111111111111111111111111111111111111111
printf '%s\n' 'TRADINGBOT_PROD_WALLET=pipeline-test-placeholder' 'COMPOSE_PROFILES=live' > "$PIPELINE_TEST_EXPLICIT_ENV"
: > "$PIPELINE_TEST_CONFIG_LOCK"
cat > "$test_dir/bin/docker" <<'DOCKER'
#!/bin/sh
set -eu

if [ "$1" = update ]; then
    [ "$*" = 'update --restart no stopped-executor' ] || exit 109
    printf '%s\n' disable-restart >> "$PIPELINE_TEST_COMMANDS"
    [ "${PIPELINE_TEST_FAIL_AT-}" != disable-restart ] || exit 110
    exit 0
fi
if [ "$1" = inspect ]; then
    [ "$*" = 'inspect --format {{.HostConfig.RestartPolicy.Name}} stopped-executor' ] || exit 112
    printf '%s\n' inspect-restart >> "$PIPELINE_TEST_COMMANDS"
    [ "${PIPELINE_TEST_FAIL_AT-}" != inspect-restart ] || exit 113
    printf '%s\n' "${PIPELINE_TEST_RESTART_POLICY:-always}"
    exit 0
fi

[ -z "${COMPOSE_PROJECT_NAME+x}" ] || exit 71
[ -z "${COMPOSE_FILE+x}" ] || exit 72
[ "${COMPOSE_PROFILES-unset}" = "" ] || exit 97
[ -z "${TRADINGBOT_PROD_ENV_FILE+x}" ] || exit 73
[ -z "${TRADINGBOT_PROD_WALLET+x}" ] || exit 74
[ "${TRADINGBOT_PROD_DEPLOYMENT_ID-}" != inherited ] || exit 75
[ "${TRADINGBOT_PROD_GO_BUILD_IMAGE-}" = "${PIPELINE_TEST_EXPECTED_BUILD_IMAGE-}" ] || exit 91
[ "$#" -ge 8 ] || exit 76
[ "$1 $2 $3 $4 $6 ${7##*/}" = 'compose --project-name tradingbot-prod --env-file --file compose.prod.yaml' ] || exit 77
[ -f "$5" ] || exit 78
case "$PIPELINE_TEST_ENV_MODE" in
    explicit) cmp -s "$5" "$PIPELINE_TEST_EXPLICIT_ENV" || exit 79 ;;
    generated) ! cmp -s "$5" "$PIPELINE_TEST_EXPLICIT_ENV" || exit 80 ;;
    *) exit 81 ;;
esac

shift 7
profile=none
if [ "$1" = --profile ]; then
    [ "$2" = live ] || exit 92
    profile=$2
    shift 2
fi
subcommand=$1
shift
if [ "$subcommand" = up ] && [ "${1-}" = --no-start ]; then
    [ "$profile" = live ] || exit 114
    [ "$*" = '--no-start --no-deps --force-recreate --no-build --pull never jupiter-autotrade' ] || exit 115
    printf '%s\n' prepare-executor >> "$PIPELINE_TEST_COMMANDS"
    [ "${PIPELINE_TEST_FAIL_AT-}" != prepare-executor ] || exit 116
    exit 0
fi
if [ "$subcommand" = ps ] && [ "$*" = '--all --quiet jupiter-autotrade' ]; then
    [ "$profile" = live ] || exit 111
    printf '%s\n' find-executor >> "$PIPELINE_TEST_COMMANDS"
    if [ "${PIPELINE_TEST_EXECUTOR_PRESENT:-true}" = true ]; then
        printf '%s\n' stopped-executor
    fi
    exit 0
fi
case "$subcommand" in
    up|ps|config|pull)
        [ "$profile" = "${PIPELINE_TEST_EXPECTED_PROFILE:-none}" ] || exit 93 ;;
    build)
        [ "$profile" = "${PIPELINE_TEST_EXPECTED_BUILD_PROFILE:-${PIPELINE_TEST_EXPECTED_PROFILE:-none}}" ] || exit 94 ;;
    stop)
        [ "$profile" = live ] || exit 95 ;;
esac
printf '%s\n' "$subcommand" >> "$PIPELINE_TEST_COMMANDS"
case "$subcommand" in
    config) [ "$*" = --quiet ] || exit 82 ;;
    pull) [ "$*" = '--ignore-buildable --policy missing' ] || exit 83 ;;
    build) [ "$#" -eq 0 ] || exit 84 ;;
    stop) [ "$*" = jupiter-autotrade ] || exit 96 ;;
    up)
        [ "$*" = '--detach --no-build --pull never --remove-orphans --wait --wait-timeout 240' ] || exit 85
        [ -n "${TRADINGBOT_PROD_DEPLOYMENT_ID-}" ] || exit 86
        printf '%s\n' "$TRADINGBOT_PROD_DEPLOYMENT_ID" >> "$PIPELINE_TEST_IDS"
        ;;
    ps) [ "$#" -eq 0 ] || exit 87 ;;
    *) exit 88 ;;
esac
[ "$subcommand" != "${PIPELINE_TEST_FAIL_AT-}" ] || exit 90
DOCKER
chmod +x "$test_dir/bin/docker"
cat > "$test_dir/bin/python" <<'PYTHON'
#!/bin/sh
set -eu
[ -z "${TRADINGBOT_PROD_CONFIG_LOCK+x}" ] || exit 98
[ -z "${TRADINGBOT_PROD_EXPECTED_CONFIG_LOCK_SHA256+x}" ] || exit 99
[ -z "${TRADINGBOT_PROD_WALLET+x}" ] || exit 100
[ -z "${COMPOSE_PROFILES+x}" ] || exit 101
[ "$#" -eq 8 ] || exit 102
[ "${1##*/} $2 $3 $5 $7" = 'prod_config_lock.py verify --env-file --lock --expected-sha256' ] || exit 103
cmp -s "$4" "$PIPELINE_TEST_EXPLICIT_ENV" || exit 104
[ "$6" = "$PIPELINE_TEST_CONFIG_LOCK" ] || exit 105
[ "$(printf '%s' "$8" | tr '[:upper:]' '[:lower:]')" = "$PIPELINE_TEST_EXPECTED_LOCK" ] || exit 106
printf '%s\n' lock >> "$PIPELINE_TEST_COMMANDS"
[ "${PIPELINE_TEST_FAIL_AT-}" != lock ] || exit 107
if [ "${PIPELINE_TEST_FAIL_AT-}" = lock-after-build ] && grep -qx build "$PIPELINE_TEST_COMMANDS"; then
    exit 108
fi
PYTHON
chmod +x "$test_dir/bin/python"

export PATH="$test_dir/bin:$PATH"
export TMPDIR="$test_dir"
export COMPOSE_PROJECT_NAME=tradingbot-dev COMPOSE_FILE=compose.yaml COMPOSE_PROFILES=live
export TRADINGBOT_PROD_ENV_FILE="$PIPELINE_TEST_EXPLICIT_ENV"
export TRADINGBOT_PROD_CONFIG_LOCK="$PIPELINE_TEST_CONFIG_LOCK"
export TRADINGBOT_PROD_EXPECTED_CONFIG_LOCK_SHA256="$PIPELINE_TEST_EXPECTED_LOCK"
export TRADINGBOT_PROD_WALLET=inherited TRADINGBOT_PROD_DEPLOYMENT_ID=inherited
export TRADINGBOT_PROD_GO_BUILD_IMAGE=local/go-build-cache:example
export PIPELINE_TEST_ENV_MODE=explicit
unset PIPELINE_TEST_EXPECTED_BUILD_IMAGE

assert_commands() {
    actual=$(paste -sd , "$PIPELINE_TEST_COMMANDS")
    [ "$actual" = "$1" ] || fail "Expected Compose commands $1, got $actual."
}

expect_sequence() {
    expected=$1
    shift
    : > "$PIPELINE_TEST_COMMANDS"
    sh "$pipeline" "$@" || fail "Deployment unexpectedly failed for: $*"
    assert_commands "$expected"
}

cd "$test_dir"
expect_sequence config --validate-only
expect_sequence lock --validate-only --config-lock "$PIPELINE_TEST_CONFIG_LOCK" --expected-config-lock-sha256 "$PIPELINE_TEST_EXPECTED_LOCK"
expect_sequence lock,pull,build,lock,find-executor,disable-restart,stop,up,ps
expect_sequence lock,pull,build,lock,find-executor,disable-restart,stop,up,ps --env-file "$PIPELINE_TEST_EXPLICIT_ENV" \
    --config-lock "$PIPELINE_TEST_CONFIG_LOCK" --expected-config-lock-sha256 "$PIPELINE_TEST_EXPECTED_LOCK"
PIPELINE_TEST_EXPECTED_PROFILE=live expect_sequence lock,pull,build,lock,find-executor,inspect-restart,up,ps --enable-live
PIPELINE_TEST_EXPECTED_PROFILE=live PIPELINE_TEST_RESTART_POLICY=no \
    expect_sequence lock,pull,build,lock,find-executor,inspect-restart,prepare-executor,up,ps --enable-live
[ "$(sort -u "$PIPELINE_TEST_IDS")" = "$PIPELINE_TEST_EXPECTED_LOCK" ] || fail 'Deployments with the same approval must get the same label.'
PIPELINE_TEST_EXPECTED_LOCK=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
PIPELINE_TEST_EXECUTOR_PRESENT=false expect_sequence lock,pull,build,lock,find-executor,up,ps \
    --expected-config-lock-sha256 AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
[ "$(tail -n 1 "$PIPELINE_TEST_IDS")" = "$PIPELINE_TEST_EXPECTED_LOCK" ] || fail 'A new approval must change the label using the canonical digest.'
PIPELINE_TEST_EXPECTED_LOCK=$TRADINGBOT_PROD_EXPECTED_CONFIG_LOCK_SHA256
PIPELINE_TEST_EXPECTED_BUILD_PROFILE=live expect_sequence config,pull,build --build-only --env-file "$PIPELINE_TEST_EXPLICIT_ENV"
PIPELINE_TEST_ENV_MODE=generated
PIPELINE_TEST_EXPECTED_BUILD_IMAGE=$TRADINGBOT_PROD_GO_BUILD_IMAGE \
    PIPELINE_TEST_EXPECTED_BUILD_PROFILE=live expect_sequence config,pull,build --build-only
unset TRADINGBOT_PROD_GO_BUILD_IMAGE
PIPELINE_TEST_EXPECTED_BUILD_PROFILE=live expect_sequence config,pull,build --build-only

mkdir "$TMPDIR/tradingbot-prod.deploy.lock.d"
: > "$PIPELINE_TEST_COMMANDS"
if sh "$pipeline" --build-only 2>"$test_dir/lock-error"; then
    fail 'Build-only proceeded while production images were locked.'
fi
assert_commands config
rm -f "$test_dir/lock-error"
rmdir "$TMPDIR/tradingbot-prod.deploy.lock.d"
PIPELINE_TEST_ENV_MODE=explicit

: > "$PIPELINE_TEST_COMMANDS"
if TRADINGBOT_PROD_EXPECTED_CONFIG_LOCK_SHA256= sh "$pipeline" 2>"$test_dir/lock-error"; then
    fail 'Deployment proceeded without an external lock digest.'
fi
assert_commands ''

for step in lock pull build lock-after-build disable-restart stop up; do
    : > "$PIPELINE_TEST_COMMANDS"
    if PIPELINE_TEST_FAIL_AT=$step sh "$pipeline"; then
        fail "Deployment unexpectedly continued after $step failed."
    fi
    case "$step" in
        lock) assert_commands lock ;;
        pull) assert_commands lock,pull ;;
        build) assert_commands lock,pull,build ;;
        lock-after-build) assert_commands lock,pull,build,lock ;;
        disable-restart) assert_commands lock,pull,build,lock,find-executor,disable-restart ;;
        stop) assert_commands lock,pull,build,lock,find-executor,disable-restart,stop ;;
        up) assert_commands lock,pull,build,lock,find-executor,disable-restart,stop,up ;;
    esac
done

for step in inspect-restart prepare-executor; do
    : > "$PIPELINE_TEST_COMMANDS"
    if PIPELINE_TEST_EXPECTED_PROFILE=live PIPELINE_TEST_RESTART_POLICY=no PIPELINE_TEST_FAIL_AT=$step sh "$pipeline" --enable-live; then
        fail "Deployment unexpectedly continued after $step failed."
    fi
    case "$step" in
        inspect-restart) assert_commands lock,pull,build,lock,find-executor,inspect-restart ;;
        prepare-executor) assert_commands lock,pull,build,lock,find-executor,inspect-restart,prepare-executor ;;
    esac
done

printf '%s\n' 'Production deployment script checks passed.'
