#!/bin/sh
# Refresh the embedded models.dev snapshot used as the offline default catalog.
set -eu
root="$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)"
dest="$root/internal/modelcatalog/data/models.json"
tmp="$(mktemp "$(dirname "$dest")/.models.json.XXXXXX")"
trap '[ ! -f "$tmp" ] || rm -f -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
curl -fsSL -A 'YunmengZe/0' --max-time 60 -o "$tmp" https://models.dev/models.json
python3 - "$tmp" <<'PY'
import json
import os
import sys
from pathlib import Path

path = Path(sys.argv[1])
try:
    catalog = json.loads(path.read_bytes())
except ValueError as exc:
    raise SystemExit(f"invalid model catalog JSON: {exc}")
if not isinstance(catalog, dict) or not catalog:
    raise SystemExit("empty or invalid model catalog")

MAX_INT64 = (1 << 63) - 1
projected = {}


def has_id(value):
    return isinstance(value, str) and any(char > " " and not char.isspace() for char in value)


def project_model(key, model):
    if not isinstance(model, dict):
        raise SystemExit(f"model catalog entry {key!r} must be an object")
    model_id = model.get("id")
    if not has_id(model_id):
        raise SystemExit(f"model catalog entry {key!r} requires a non-empty id")
    limits = model.get("limit")
    if not isinstance(limits, dict):
        raise SystemExit(f"model catalog entry {key!r} requires a limit object")
    context = limits.get("context")
    output = limits.get("output", 0)
    for field, value in (("context", context), ("output", output)):
        if type(value) is not int or not 0 <= value <= MAX_INT64:
            raise SystemExit(f"model catalog entry {key!r} requires integer limit.{field} in [0, {MAX_INT64}]")
    projected[key] = {"id": model_id, "limit": {"context": context, "output": output}}


for key, entry in catalog.items():
    if not has_id(key) or not isinstance(entry, dict):
        raise SystemExit(f"invalid model catalog entry: {key!r}")
    if "models" not in entry:
        project_model(key, entry)
        continue
    models = entry["models"]
    if not isinstance(models, dict):
        raise SystemExit(f"provider {key!r} requires a models object")
    for model_key, model in models.items():
        if not has_id(model_key):
            raise SystemExit(f"provider {key!r} has an empty model key")
        project_model(f"{key}/{model_key}", model)

if not any(m["limit"]["context"] > 0 for m in projected.values()):
    raise SystemExit("model catalog contains no models with a positive context limit")

with path.open("w", encoding="utf-8") as target:
    json.dump(projected, target, ensure_ascii=False, separators=(",", ":"))
    target.flush()
    os.fsync(target.fileno())
PY
chmod 0644 "$tmp"
mv -f "$tmp" "$dest"
echo "updated $dest ($(wc -c < "$dest") bytes)"
