#!/bin/sh
# Disposable Linux integration profile. The named volumes are kept for diagnostics.
set -eu
case "${1:-}" in
    configure)
        : "${CAUSALATCH_DURABLE_FIXTURES:?set a private directory for test credentials}"
        umask 077
        mkdir -p "$CAUSALATCH_DURABLE_FIXTURES"
        dir=$(cd "$CAUSALATCH_DURABLE_FIXTURES" && pwd)
        openssl rand -hex 24 | tr -d '\n' > "$dir/writer"
        openssl rand -hex 24 | tr -d '\n' > "$dir/reader"
        writer=$(sha256sum "$dir/writer" | cut -d ' ' -f 1)
        reader=$(sha256sum "$dir/reader" | cut -d ' ' -f 1)
        sed -e "s/WRITER_SHA256/$writer/" -e "s/READER_SHA256/$reader/" \
            deploy/durable-users.xml.template > "$dir/users.xml"
        {
            printf '<clickhouse><users>\n'
            sed -n '/<spool_reader>/,/<\/spool_reader>/p' "$dir/users.xml"
            printf '</users></clickhouse>\n'
        } > "$dir/console-reader.xml"
        sudo chown 65532:65532 "$dir/writer"
        sudo chown 101:101 "$dir/users.xml"
        sudo chown 101:101 "$dir/console-reader.xml"
        ;;
    *)
        echo "usage: CAUSALATCH_DURABLE_FIXTURES=/private/test/path sh $0 configure" >&2
        exit 2
        ;;
esac
