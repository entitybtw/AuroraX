#!/bin/sh
# Boot-time extension seeding.
#
# Imports every extension bundle shipped under $AURORA_SEED_EXTENSIONS_DIR
# through the admin API (idempotent: ids already stored are skipped), then
# applies the ids listed in AURORA_SEED_APPLY.
set -eu

DIR="${AURORA_SEED_EXTENSIONS_DIR:-/opt/aurorax-extensions}"
APPLY="${AURORA_SEED_APPLY:-}"
BASE="http://127.0.0.1:${PORT:-8080}"
KEY="${AURORA_MASTER_KEY:-}"

if [ "${AURORA_SEED_DISABLE:-false}" = "true" ] || [ ! -d "$DIR" ]; then
	exit 0
fi
if [ -z "$KEY" ]; then
	echo "seed-extensions: AURORA_MASTER_KEY is unset, skipping" >&2
	exit 0
fi

i=0
while [ "$i" -lt 60 ]; do
	curl -fsS -m 2 "$BASE/health" >/dev/null 2>&1 && break
	i=$((i + 1))
	sleep 1
done

auth="Authorization: Bearer $KEY"
existing="$(curl -fsS -H "$auth" "$BASE/admin/api/v1/sidecar/extensions" 2>/dev/null \
	| jq -r '.extensions[]?.id' 2>/dev/null || true)"

for file in "$DIR"/*.json; do
	[ -e "$file" ] || continue
	id="$(jq -r '.id // empty' "$file" 2>/dev/null || true)"
	[ -n "$id" ] || continue
	if printf '%s\n' "$existing" | grep -qx "$id"; then
		continue
	fi
	if curl -fsS -X POST -H "$auth" -H 'Content-Type: application/json' \
		--data-binary "@$file" \
		"$BASE/admin/api/v1/sidecar/extensions/import" >/dev/null; then
		echo "seed-extensions: imported $id"
	else
		echo "seed-extensions: import failed for $id" >&2
	fi
done

for id in $(printf '%s' "$APPLY" | tr ',' ' '); do
	[ -n "$id" ] || continue
	code="$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "$auth" \
		-H 'Content-Type: application/json' -d '{}' \
		"$BASE/admin/api/v1/sidecar/extensions/$id/apply")"
	echo "seed-extensions: apply $id -> $code"
done
