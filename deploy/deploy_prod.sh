#!/bin/sh
set -efu

usage() {
    printf '%s\n' 'Usage: sh deploy/deploy_prod.sh [--build-only | --validate-only] [--env-file PATH]'
}

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

mode=deploy
env_file=
while [ "$#" -gt 0 ]; do
    case "$1" in
        --build-only|--validate-only)
            [ "$mode" = deploy ] || fail 'Select only one mode.'
            mode=$1
            ;;
        --env-file)
            [ "$#" -gt 1 ] && [ -n "$2" ] && [ -z "$env_file" ] || fail 'Pass one path to --env-file.'
            env_file=$2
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

[ -f "$env_file" ] || fail 'Set TRADINGBOT_PROD_ENV_FILE or pass --env-file PATH.'
env_dir=$(CDPATH= cd -P "$(dirname "$env_file")" && pwd)
env_file=$env_dir/$(basename "$env_file")

# Compose gives inherited variables precedence over --env-file. Limit cleanup
# to this process and keep Docker context, credentials and proxy settings.
inherited=$(env | cut -d= -f1)
for name in $inherited; do
    case "$name" in
        *[!A-Za-z0-9_]*) continue ;;
        TRADINGBOT_*|COMPOSE_*) unset "$name" ;;
    esac
done

if [ -n "$build_image" ]; then
    export TRADINGBOT_PROD_GO_BUILD_IMAGE="$build_image"
fi

compose() {
    docker compose --project-name tradingbot-prod --env-file "$env_file" \
        --file "$script_dir/compose.prod.yaml" "$@"
}

compose config --quiet
[ "$mode" != --validate-only ] || exit 0

lock_path=${TMPDIR:-/tmp}/tradingbot-prod.deploy.lock.d
mkdir "$lock_path" || fail "Could not acquire the production deployment lock: $lock_path"
deploy_lock=$lock_path
compose pull --ignore-buildable --policy missing
compose build
[ "$mode" != --build-only ] || exit 0

TRADINGBOT_PROD_DEPLOYMENT_ID="$(date -u +%Y%m%dT%H%M%SZ)-$$"
export TRADINGBOT_PROD_DEPLOYMENT_ID
compose up --detach --no-build --pull never --remove-orphans --wait --wait-timeout 240
compose ps
