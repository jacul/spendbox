# SpendBox

Self-hosted, local-only PDF bank statement analyzer built as a single static Go binary for low-RAM Linux servers.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img src="docs/images/overview-light.png" alt="SpendBox Overview: the sentence “You spent $4,055 in November, which is normal for you”, a chart of the spending by month, and a list of things to check.">
</picture>

All pictures show the invented data of `spendbox demo`.

## What It Tells You
The Overview answers four questions, in this order:

1. **How much did you spend, and is it normal?** One sentence gives the answer. SpendBox compares each month, quarter, or year with your own earlier periods. The color shows the result before you read: blue is normal, orange is more than usual, and green is less.
2. **What was different, and why?** Only the categories with a real change are at the top, with the merchants that caused it.
3. **What needs a look?** Possible double charges, price changes, new and stopped repeating bills, and statements that SpendBox could not import.
4. **How much did you keep?** Your income, divided into repeating bills, all other spending, and savings.

<table>
  <tr>
    <td width="77%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/images/higher-month-dark.png">
        <img src="docs/images/higher-month-light.png" alt="A month with more spending than usual, with an orange top area and the income chart.">
      </picture>
    </td>
    <td width="23%">
      <picture>
        <source media="(prefers-color-scheme: dark)" srcset="docs/images/phone-dark.png">
        <img src="docs/images/phone-light.png" alt="A month with less spending than usual on a phone, with a green top area.">
      </picture>
    </td>
  </tr>
</table>

The other pages:
- **Transactions:** search, filter, and change the category of each transaction.
- **To label:** the merchants without a category, with the largest amounts first. You can label them once or save a rule.
- **Statements:** one square for each account and month shows if the totals agree with the bank.
- **Rules:** the text rules that choose a category for each merchant.

You can undo a new label or rule from the message that follows it. The pages have a light and a dark mode that follow your device, and a choice in the menu. They need Safari 17.5, Chrome 123, Firefox 120, or a later version.

## Key Features
- **Zero cloud LLM exposure:** All PDF extraction, reconciliation, categorization, and analytics run locally.
- **Replaceable sync inbox:** Watches a local synced folder (`/data/finance/sync/Inbox/`) fed by the bundled one-way Google Drive sync (`rclone`), Syncthing, or `rsync`, and auto-files verified PDFs into `Archive/<account>/<YYYY>/<YYYY-MM>_<account>.pdf` (or `NeedsReview/` on parse/checksum failure).
- **Penny-exact reconciliation gate:** Verifies extracted debit, credit, and balance totals against each PDF's printed summary figures before accepting a statement.
- **Plain, inspectable storage:** YAML configs (`accounts.yaml`, `categories.yaml`, `rules.yaml`) + per-statement JSON + `overrides.json` + symlink-safe rolling `.tar.gz` backups.
- **Built-in password auth & CSRF protection:** `HttpOnly; SameSite=Strict` session cookies with `PBKDF2-SHA256` password hashing (`spendbox hash-password`), no external identity provider required.
- **Human-operated updates:** Read-only GitHub Releases update banner + Web UI "Update Now" button triggering an isolated root `systemd` path unit (`spendbox-updater.service`) with SHA-256 verification, downgrade protection, pre-update snapshot, and automatic health-check rollback.

## Quick Demo (Synthetic PDFs)
```bash
go build -o spendbox ./cmd/spendbox
./spendbox demo -listen 127.0.0.1:8766
```
Open `http://127.0.0.1:8766` to explore 2 years of synthetic Checking + Credit Card PDFs (transfer pairing, refund netting, human labeling queue, and 1 intentionally mismatched PDF in `NeedsReview`).

## Installing on a Linux Server
```bash
curl -fsSL https://raw.githubusercontent.com/<owner>/spendbox/v0.1.0/deploy/install.sh \
  | SPENDBOX_GITHUB_REPO="<owner>/spendbox" sudo -E bash -s v0.1.0
```
The installer creates an unprivileged `spendbox` user, generates an initial Web UI password (stored hashed in `/etc/spendbox/env`), installs `systemd` units, and starts the server on port `8766`.

## Setting Up Cloud Folder Sync (Optional)
SpendBox is transport-agnostic—any tool syncing `Inbox/`, `NeedsReview/`, and `Archive/` into `/data/finance/sync/` works. For Google Drive with least-privilege isolation:
1. Share a single `Finance/` folder (**Editor**) from your main Drive to a dedicated secondary Google account.
2. On your workstation, run `rclone authorize "drive"` using that secondary account.
3. On your server, save the remote config to `/var/lib/spendbox/rclone.conf` (`chown spendbox:spendbox`, `chmod 600`—kept writable by `spendbox` so `rclone` can save refreshed OAuth tokens).
4. Place an empty `.rclone-check` sentinel file in both the remote `Finance/` folder and `/data/finance/sync/`, then enable `spendbox-sync.timer`:
   ```bash
   sudo systemctl enable --now spendbox-sync.timer
   ```

Every 15 minutes the sync pulls new PDFs from `Finance/Inbox/`, asks SpendBox to ingest them, then moves each original on Drive into `Archive/<account>/<YYYY>/` (or `NeedsReview/`), so `Inbox/` empties itself. It never deletes anything on Drive: Google only lets a file's owner delete it, and the files you upload stay owned by your main account.

## Adding Your Bank Parsers (Privacy-Safe)
Keep your bank-specific configs locally in `/etc/spendbox/config.yaml` and `/data/finance/config/accounts.yaml`:
```bash
# 1. Generate a privacy-scrubbed layout preview locally (preserves headers & columns)
./spendbox redact statement.pdf > redacted_layout.txt

# 2. Configure the parser profile in /etc/spendbox/config.yaml and account in accounts.yaml

# 3. Verify penny-exact reconciliation locally before dropping into Inbox
./spendbox dry-run -config /etc/spendbox/config.yaml -data /data/finance statement.pdf
```

## Notice
Personal self-hosted project. All rights reserved; provided "as is", without warranty of any kind.

