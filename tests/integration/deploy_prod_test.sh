#!/bin/sh
set -eu

repo=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
pipeline="$repo/deploy/deploy_prod.sh"
test_dir=$(mktemp -d)

cleanup() {
    rm -f -- "$test_dir/bin/docker" "$test_dir/commands" "$test_dir/deployment-ids" \
        "$test_dir/prod env" "$test_dir/lock-error"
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
printf '%s\n' 'TRADINGBOT_PROD_WALLET=pipeline-test-placeholder' > "$PIPELINE_TEST_EXPLICIT_ENV"
cat > "$test_dir/bin/docker" <<'DOCKER'
#!/bin/sh
set -eu

[ -z "${COMPOSE_PROJECT_NAME+x}" ] || exit 71
[ -z "${COMPOSE_FILE+x}" ] || exit 72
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

subcommand=$8
shift 8
printf '%s\n' "$subcommand" >> "$PIPELINE_TEST_COMMANDS"
case "$subcommand" in
    config) [ "$*" = --quiet ] || exit 82 ;;
    pull) [ "$*" = '--ignore-buildable --policy missing' ] || exit 83 ;;
    build) [ "$#" -eq 0 ] || exit 84 ;;
    up)
        case " $* " in
            *' --wait '*) ;;
            *) exit 85 ;;
        esac
        [ -n "${TRADINGBOT_PROD_DEPLOYMENT_ID-}" ] || exit 86
        printf '%s\n' "$TRADINGBOT_PROD_DEPLOYMENT_ID" >> "$PIPELINE_TEST_IDS"
        ;;
    ps) [ "$#" -eq 0 ] || exit 87 ;;
    *) exit 88 ;;
esac
[ "$subcommand" != "${PIPELINE_TEST_FAIL_AT-}" ] || exit 90
DOCKER
chmod +x "$test_dir/bin/docker"

export PATH="$test_dir/bin:$PATH"
export TMPDIR="$test_dir"
export COMPOSE_PROJECT_NAME=tradingbot-dev COMPOSE_FILE=compose.yaml
export TRADINGBOT_PROD_ENV_FILE="$PIPELINE_TEST_EXPLICIT_ENV"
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
expect_sequence config,pull,build,up,ps
expect_sequence config,pull,build,up,ps --env-file "$PIPELINE_TEST_EXPLICIT_ENV"
[ "$(sort -u "$PIPELINE_TEST_IDS" | wc -l)" -eq 2 ] || fail 'Full deployments must get distinct IDs.'
expect_sequence config,pull,build --build-only --env-file "$PIPELINE_TEST_EXPLICIT_ENV"
PIPELINE_TEST_ENV_MODE=generated
PIPELINE_TEST_EXPECTED_BUILD_IMAGE=$TRADINGBOT_PROD_GO_BUILD_IMAGE \
    expect_sequence config,pull,build --build-only
unset TRADINGBOT_PROD_GO_BUILD_IMAGE
expect_sequence config,pull,build --build-only

mkdir "$TMPDIR/tradingbot-prod.deploy.lock.d"
: > "$PIPELINE_TEST_COMMANDS"
if sh "$pipeline" --build-only 2>"$test_dir/lock-error"; then
    fail 'Build-only proceeded while production images were locked.'
fi
assert_commands config
rm -f "$test_dir/lock-error"
rmdir "$TMPDIR/tradingbot-prod.deploy.lock.d"
PIPELINE_TEST_ENV_MODE=explicit

for step in config pull build up; do
    : > "$PIPELINE_TEST_COMMANDS"
    if PIPELINE_TEST_FAIL_AT=$step sh "$pipeline"; then
        fail "Deployment unexpectedly continued after $step failed."
    fi
    case "$step" in
        config) assert_commands config ;;
        pull) assert_commands config,pull ;;
        build) assert_commands config,pull,build ;;
        up) assert_commands config,pull,build,up ;;
    esac
done

printf '%s\n' 'Production deployment script checks passed.'
