#!/usr/bin/env bash
# Smoke-test a built onebox-postgres image: start it, create every bundled
# extension, exercise each one, and check that build-only tools stayed out.
# Usage: build/package/postgres-verify.sh IMAGE
set -euo pipefail
if [ "$#" -ne 1 ]; then
  echo "usage: $0 IMAGE" >&2
  exit 2
fi
CANDIDATE=$1
container=onebox-postgres-verify-$$
trap 'docker rm -f "$container" >/dev/null 2>&1 || true' EXIT
docker run -d --name "$container" -e POSTGRES_PASSWORD=test "$CANDIDATE" \
  -c shared_preload_libraries=pg_cron,pgaudit,pg_stat_statements \
  -c cron.database_name=postgres \
  -c cron.use_background_workers=on
for attempt in $(seq 1 60); do
  # The entrypoint init server listens only on the Unix socket; TCP
  # answers only once the real server is up.
  if docker exec "$container" pg_isready -h 127.0.0.1 -U postgres -d postgres >/dev/null 2>&1; then
    break
  fi
  if [ "$attempt" -eq 60 ]; then
    docker logs "$container"
    exit 1
  fi
  sleep 1
done
docker exec "$container" psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  -c 'CREATE EXTENSION vector' \
  -c 'CREATE EXTENSION vectorscale' \
  -c 'CREATE EXTENSION postgis' \
  -c 'CREATE EXTENSION pg_cron' \
  -c 'CREATE EXTENSION pgaudit' \
  -c 'CREATE EXTENSION pg_repack' \
  -c 'CREATE EXTENSION pg_partman' \
  -c 'CREATE EXTENSION hypopg' \
  -c 'CREATE EXTENSION pg_stat_statements' \
  -c "SELECT '[1,2,3]'::vector <-> '[1,2,4]'::vector" \
  -c 'CREATE TABLE onebox_vectorscale(id bigint, embedding vector(3))' \
  -c "INSERT INTO onebox_vectorscale VALUES (1, '[1,2,3]'), (2, '[4,5,6]'), (3, '[7,8,9]')" \
  -c 'CREATE INDEX onebox_vectorscale_diskann ON onebox_vectorscale USING diskann (embedding vector_l2_ops)' \
  -c "SELECT indexdef FROM pg_indexes WHERE indexname = 'onebox_vectorscale_diskann'" \
  -c 'SET enable_seqscan = off' \
  -c "SELECT id FROM onebox_vectorscale ORDER BY embedding <-> '[1,2,3]' LIMIT 1" \
  -c "SELECT ST_AsText(ST_Point(1, 2))" \
  -c "SELECT cron.schedule('onebox-smoke', '0 0 * * *', 'SELECT 1')" \
  -c "SELECT cron.unschedule('onebox-smoke')" \
  -c 'CREATE TABLE onebox_hypopg(id bigint)' \
  -c "SELECT indexrelid IS NOT NULL FROM hypopg_create_index('CREATE INDEX ON onebox_hypopg(id)')" \
  -c "SELECT extname, extversion FROM pg_extension WHERE extname IN ('vector', 'vectorscale', 'postgis', 'pg_cron', 'pgaudit', 'pg_repack', 'pg_partman', 'hypopg', 'pg_stat_statements') ORDER BY extname"
docker exec "$container" pg_repack --version
docker exec "$container" wal-g --version
# WAL-G reaches object storage over TLS and needs the CA bundle.
docker exec "$container" test -s /etc/ssl/certs/ca-certificates.crt
# Build tools belong to the pgvector-build and fetch stages only.
if docker exec "$container" sh -c 'for tool in gcc cc clang make ld llvm-config curl unzip; do command -v "$tool" && exit 0; done; ls -d /usr/lib/llvm-*/bin/clang 2>/dev/null && exit 0; exit 1'; then
  echo "::error::build tools leaked into the final image"
  exit 1
fi

