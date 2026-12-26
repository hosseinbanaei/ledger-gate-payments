#!/usr/bin/env bash
# Writes .env with fresh random secrets. Refuses to overwrite an existing file.
set -euo pipefail
cd "$(dirname "$0")/.."
if [ -e .env ]; then
    echo ".env already exists" >&2
    exit 1
fi
umask 077
{
    echo "POSTGRES_PASSWORD=$(openssl rand -hex 24)"
    echo "LG_SECRET_KEY=$(openssl rand -base64 32)"
    echo "LG_DEMO_WEBHOOK_SECRET=whsec_$(openssl rand -hex 32)"
    echo "GRAFANA_PASSWORD=$(openssl rand -hex 16)"
} > .env
echo "wrote .env"
