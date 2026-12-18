#!/bin/sh
set -efu

usage() {
    printf '%s\n' 'Usage: sh deploy/deploy_prod.sh [--build-only | --validate-only] [--env-file PATH] [--enable-live] [--operations [--jupiter-reports]]' \
        '       [--market-follow-up] [--config-lock PATH --expected-config-lock-sha256 HEX]'
}

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

timed() {
    stage=$1
    shift
    started=$(date +%s)
    printf 'Production: %s\n' "$stage"
    "$@"
    printf 'Production: %s completed in %ss\n' "$stage" "$(( $(date +%s) - started ))"
}

mode=deploy
env_file=
config_lock=
expected_config_lock=
enable_live=false
operations=false
jupiter_reports=false
market_follow_up=false
while [ "$#" -gt 0 ]; do
    case "$1" in
        --build-only|--validate-only)
            [ "$mode" = deploy ] || fail 'Select only one mode.'
            mode=$1
            ;;
        --enable-live)
            [ "$enable_live" = false ] || fail 'Pass --enable-live only once.'
            enable_live=true
            ;;
        --operations)
            [ "$operations" = false ] || fail 'Pass --operations only once.'
            operations=true
            ;;
        --jupiter-reports)
            [ "$jupiter_reports" = false ] || fail 'Pass --jupiter-reports only once.'
            jupiter_reports=true
            ;;
        --market-follow-up)
            [ "$market_follow_up" = false ] || fail 'Pass --market-follow-up only once.'
            market_follow_up=true
            ;;
        --env-file)
            [ "$#" -gt 1 ] && [ -n "$2" ] && [ -z "$env_file" ] || fail 'Pass one path to --env-file.'
            env_file=$2
            shift
            ;;
        --config-lock)
            [ "$#" -gt 1 ] && [ -n "$2" ] && [ -z "$config_lock" ] || fail 'Pass one path to --config-lock.'
            config_lock=$2
            shift
            ;;
        --expected-config-lock-sha256)
            [ "$#" -gt 1 ] && [ -n "$2" ] && [ -z "$expected_config_lock" ] || fail 'Pass one hash to --expected-config-lock-sha256.'
            expected_config_lock=$2
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done

[ "$enable_live" = false ] || [ "$mode" != --build-only ] || fail '--enable-live requires deployment or validation.'
[ "$operations" = false ] || [ "$mode" != --build-only ] || fail '--operations requires deployment or validation.'
[ "$jupiter_reports" = false ] || [ "$operations" = true ] || fail '--jupiter-reports requires --operations.'
[ "$market_follow_up" = false ] || [ "$mode" != --build-only ] || fail '--market-follow-up requires deployment or validation.'

script_dir=$(CDPATH= cd -P "$(dirname "$0")" && pwd)
build_env_dir=
build_image=
deploy_lock=
cleanup() {
    if [ -n "$deploy_lock" ]; then
        rmdir "$deploy_lock"
    fi
    if [ -n "$build_env_dir" ]; then
        rm -f "$build_env_dir/build.env"
        rmdir "$build_env_dir"
    fi
}
trap cleanup 0
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

if [ "$mode" = --build-only ] && [ -z "$env_file" ]; then
    build_image=${TRADINGBOT_PROD_GO_BUILD_IMAGE:-}
    # Compose interpolates all services even when only their images are built.
    build_env_dir=$(mktemp -d "${TMPDIR:-/tmp}/tradingbot-prod-build.XXXXXXXX")
    env_file=$build_env_dir/build.env
    awk -F= '/^TRADINGBOT_PROD_[A-Z0-9_]+=[[:space:]]*$/ { print $1 "=build-only" }' \
        "$script_dir/.env.prod.example" > "$env_file"
else
    env_file=${env_file:-${TRADINGBOT_PROD_ENV_FILE:-}}
fi

if [ "$mode" = deploy ]; then
    config_lock=${config_lock:-${TRADINGBOT_PROD_CONFIG_LOCK:-}}
    expected_config_lock=${expected_config_lock:-${TRADINGBOT_PROD_EXPECTED_CONFIG_LOCK_SHA256:-}}
fi
verify_lock=false
if [ "$mode" = deploy ] || [ -n "$config_lock" ] || [ -n "$expected_config_lock" ]; then
    [ -n "$config_lock" ] && [ -n "$expected_config_lock" ] || fail 'Production deployment requires a configuration lock and its independently approved SHA-256.'
    verify_lock=true
    if command -v python >/dev/null 2>&1; then
        lock_python=python
    elif command -v python3 >/dev/null 2>&1; then
        lock_python=python3
    else
        fail 'Python 3 is required to verify the production configuration lock.'
    fi
fi

[ -n "$env_file" ] || fail 'Set TRADINGBOT_PROD_ENV_FILE or pass --env-file PATH.'
if command -v cygpath >/dev/null 2>&1; then
    env_file=$(cygpath -u -- "$env_file")
    if [ "$verify_lock" = true ]; then
        config_lock=$(cygpath -u -- "$config_lock")
    fi
fi
[ -f "$env_file" ] || fail 'Set TRADINGBOT_PROD_ENV_FILE or pass --env-file PATH.'
env_dir=$(CDPATH= cd -P "$(dirname "$env_file")" && pwd)
env_file=$env_dir/$(basename "$env_file")

# Compose gives inherited variables precedence over --env-file. Limit cleanup
# to this process and keep Docker context, credentials and proxy settings.
inherited=$(env | cut -d= -f1)
for name in $inherited; do
    case "$name" in
        *[!A-Za-z0-9_]*) continue ;;
        [Tt][Rr][Aa][Dd][Ii][Nn][Gg][Bb][Oo][Tt]_*|[Cc][Oo][Mm][Pp][Oo][Ss][Ee]_*) unset "$name" ;;
    esac
done

if [ -n "$build_image" ]; then
    export TRADINGBOT_PROD_GO_BUILD_IMAGE="$build_image"
fi

compose() {
    if [ "$market_follow_up" = true ]; then
        set -- --file "$script_dir/market-follow-up.prod.compose.yaml" "$@"
    fi
    if [ "$jupiter_reports" = true ]; then
        set -- --file "$script_dir/jupiter-research-report.prod.compose.yaml" "$@"
    fi
    if [ "$operations" = true ]; then
        set -- --file "$script_dir/operations.prod.compose.yaml" "$@"
    fi
    COMPOSE_PROFILES= docker compose --project-name tradingbot-prod --env-file "$env_file" \
        --file "$script_dir/compose.prod.yaml" "$@"
}

active_compose() {
    if [ "$enable_live" = true ]; then
        compose --profile live "$@"
    else
        compose "$@"
    fi
}

check_config_lock() {
    if [ "$operations" = true ]; then
        set -- --operations
    fi
    if [ "$jupiter_reports" = true ]; then
        set -- "$@" --jupiter-reports
    fi
    if [ "$market_follow_up" = true ]; then
        set -- "$@" --market-follow-up
    fi
    "$lock_python" "$script_dir/prod_config_lock.py" verify --env-file "$env_file" \
        --lock "$config_lock" --expected-sha256 "$expected_config_lock" "$@"
}

if [ "$verify_lock" = true ]; then
    timed 'Verify approved configuration' check_config_lock
else
    active_compose config --quiet >/dev/null 2>&1 || fail 'Invalid Compose production configuration.'
fi
[ "$mode" != --validate-only ] || exit 0

lock_path=${TMPDIR:-/tmp}/tradingbot-prod.deploy.lock.d
mkdir "$lock_path" || fail "Could not acquire the production deployment lock: $lock_path"
deploy_lock=$lock_path
timed 'Pull missing service images' active_compose pull --ignore-buildable --policy missing
if [ "$mode" = --build-only ]; then
    timed 'Build application images' compose --profile live build
    exit 0
fi
timed 'Build application images' active_compose build
timed 'Recheck approved configuration' check_config_lock

# Reload mounted inputs on approval changes. Compose also detects image changes.
TRADINGBOT_PROD_DEPLOYMENT_ID=$(printf '%s' "$expected_config_lock" | tr '[:upper:]' '[:lower:]')
export TRADINGBOT_PROD_DEPLOYMENT_ID

executor=$(compose --profile live ps --all --quiet jupiter-autotrade)
if [ -n "$executor" ]; then
    if [ "$enable_live" = false ]; then
        docker update --restart no "$executor" >/dev/null
        timed 'Stop the previous Jupiter executor' compose --profile live stop jupiter-autotrade
    else
        restart_policy=$(docker inspect --format '{{.HostConfig.RestartPolicy.Name}}' "$executor")
        if [ "$restart_policy" = no ]; then
            # A non-live deploy disables restart outside the Compose model.
            timed 'Prepare the re-enabled Jupiter executor' active_compose up --no-start --no-deps \
                --force-recreate --no-build --pull never jupiter-autotrade
        fi
    fi
fi

timed 'Apply changes and wait for readiness' active_compose up --detach --no-build --pull never --remove-orphans --wait --wait-timeout 240
active_compose ps
