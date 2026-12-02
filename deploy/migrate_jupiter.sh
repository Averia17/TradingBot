#!/bin/sh
set -eu

sql_batch=$(mktemp)
trap 'rm -f "$sql_batch"' EXIT

build_batch() {
    printf '%s\n' 'SELECT pg_advisory_xact_lock(389729119);' \
        'CREATE TABLE IF NOT EXISTS jupiter_schema_migrations (filename text PRIMARY KEY);'

    for sql_file in "$1"/*.sql; do
        test -f "$sql_file" || return 1
        filename=${sql_file##*/}
        case "$filename" in
            *[!0-9a-z_.]*) return 1 ;;
        esac

        printf '%s\n' \
            "SELECT EXISTS (SELECT 1 FROM jupiter_schema_migrations WHERE filename = '$filename') AS applied" \
            '\gset' '\if :applied' '\else' "\\i $sql_file" \
            "INSERT INTO jupiter_schema_migrations VALUES ('$filename');" '\endif'
    done
}

apply_migrations() {
    build_batch "$1" > "$sql_batch"
    PGHOST="$2" PGUSER="$3" PGDATABASE="$4" PGPASSWORD="$(cat "$5")" \
        psql -X --no-password --set=ON_ERROR_STOP=1 --single-transaction --file="$sql_batch"
}

apply_migrations /migrations/reservation jupiter-reservation-db reservation live_reservation /run/secrets/reservation_db_password
apply_migrations /migrations/submission jupiter-submission-db submission live_submission /run/secrets/submission_db_password
