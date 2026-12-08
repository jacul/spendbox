#!/usr/bin/env bash
set -euo pipefail

# SpendBox Sync Wrapper (runs as unprivileged user `spendbox` via spendbox-sync.service).
# Delegates to the one-way Google Drive sync helper, which never deletes files on Drive:
# it pulls new PDFs from Inbox/, triggers SpendBox's in-process scan, then server-side moves each
# processed original into Archive/ or NeedsReview/ (see spendbox_drive_sync.py for details).

exec /usr/bin/python3 /usr/local/lib/spendbox/drive_sync.py "$@"
