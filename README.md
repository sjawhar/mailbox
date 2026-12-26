# mailbox

A Gmail triage CLI and split-pane terminal UI for multiple accounts.

Use one-shot commands with `--json` in scripts, or launch `mailbox` in a terminal for the interactive split-pane TUI. Mailbox batches Gmail metadata and multi-thread changes for efficient large inboxes, and sanitizes mail-derived text before rendering it in a terminal.

## Install

For an agent setting this up for you: [INSTALL.md](INSTALL.md).

Download the release asset for your platform, unpack it, then install the binary:

```bash
# Linux x86_64
curl -fLO https://github.com/sjawhar/mailbox/releases/latest/download/mailbox-linux-amd64.tar.gz

# macOS Apple Silicon
# curl -fLO https://github.com/sjawhar/mailbox/releases/latest/download/mailbox-darwin-arm64.tar.gz

tar -xzf mailbox-linux-amd64.tar.gz
mkdir -p "$HOME/.local/bin"
install -m 0755 mailbox "$HOME/.local/bin/mailbox"
```

For the macOS asset, replace the archive name in the `tar` command with `mailbox-darwin-arm64.tar.gz`.

Or install the latest version with Go:

```bash
go install github.com/sjawhar/mailbox/cmd/mailbox@latest
```

## Usage

Run `mailbox` without a subcommand in a terminal to open the interactive TUI. For one-shot commands:

| Command | Description |
| --- | --- |
| `mailbox inbox [--unread] [--max N] [--filter NAME]` | List inbox threads. `--unread` limits results to unread threads; `--max` defaults to 25 (range 1–500). |
| `mailbox search <query> [--max N] [--filter NAME]` | Search with Gmail query syntax. |
| `mailbox read <ref> [--full]` | Render a thread newest first; `--full` retains quoted history. |
| `mailbox open <ref>` | Open the newest HTML message in the system browser. |
| `mailbox archive (<ref>... \| --filter NAME)` | Remove `INBOX` from one or more threads, or every matching inbox thread. |
| `mailbox trash (<ref>... \| --filter NAME)` | Move one or more threads to Trash, or every matching inbox thread. |
| `mailbox mark read\|unread (<ref>... \| --filter NAME)` | Mark one or more threads read or unread. |
| `mailbox label add\|rm <name> (<ref>... \| --filter NAME)` | Add or remove a Gmail label. |
| `mailbox attachment <message-id> [filename\|index] [-o PATH\|-o -]` | List message attachment parts, or fetch one without overwriting an existing file. |
| `mailbox status [--date YYYY-MM-DD]` | Report the selected account's backend, authentication route, Gmail profile (or, for a `backend = "mcp"` account, its configured addresses and Gmail MCP request count), and cache state. |
| `mailbox send [--to RECIPIENT] [--subject SUBJECT] [--reply THREAD] [--forward THREAD] --body BODY [--attach PATH]... [--save-draft\|--send]` | Preview a compose, reply, or forward envelope; `--save-draft` creates a Gmail draft and `--send` transmits it. On `backend = "mcp"`, a reply carries no `In-Reply-To` or `References`, a forward attaches its original as `original.eml`, `application/octet-stream`, and an attached file of a composite type such as `.eml` (`message/*`, `multipart/*`) is sent as `application/octet-stream`, keeping its filename (see [Gmail MCP backend](#gmail-mcp-backend)). |
| `mailbox send --draft <draft-id> [overrides] [--send --message=<id>]` | Resume a Gmail server-side draft through the send pipeline. On `backend = "mcp"`, the preview works and `--send` is refused. |
| `mailbox drafts [--max N]` | List Gmail server-side drafts newest first. |

`inbox` and `search` assign numbered references for the selected account. A number resolves only against that account's most recent listing; every mailbox surface resolves identifiers to threads, and a raw message ID resolves to its parent thread. The two exceptions are `send --message`, which names a message within the thread, and `attachment`, which takes the literal message ID from `read` output. JSON listings expose the durable Gmail IDs, so automation should use IDs instead of numbered references.

`--filter NAME` is available on `inbox`, `search`, `archive`, `trash`, `mark`, and `label`. On listings it keeps only matching threads and reports the active filter. On actions it replaces explicit references—combining a filter with references is a usage error—and traverses the **entire inbox** before changing every matching thread, not merely the first page. A zero-match action is successful and changes nothing.

`--account NAME` selects a configured account and takes precedence over `MAILBOX_ACCOUNT`; when neither is set, mailbox uses `default_account`.

## TUI

Run `mailbox` in a terminal to open the split-pane TUI. Start in a named-filter view with `mailbox --filter github`; `f` then cycles none and each configured filter in declaration order, refetching the listing each time.

The TUI uses the Gmail REST API for every account, `backend = "mcp"` included.

| Key | Action |
| --- | --- |
| `v` | Enter select mode. Selected rows display a marker column. |
| `space` | Toggle the current row while in select mode. |
| `a` | Select all listed rows while in select mode. |
| `esc` | Leave select mode and clear its selection. |
| `f` | Cycle the active filter. |
| `#` | Move the selection, or the cursor row when nothing is selected, to Trash. |
| `r` | Reply in the system editor. |
| `c` | Prompt for a recipient and subject, then compose in the system editor. |

`d` is unbound. Other action keys use the selection when it is non-empty and otherwise use the cursor row.

For `r` and `c`, mailbox selects `$VISUAL`, then `$EDITOR`, then `vi`. It parses that value as POSIX shell words (quoting and backslash escaping only) and executes the resulting argv directly, never through a shell. The editor opens a private draft with informational envelope metadata above this exact scissors line:

```text
# ------------------------ >8 ------------------------
```

Mailbox sends only the bytes after the first exact scissors line; edits above it do not alter the envelope. A missing line refuses the send. From the confirmation screen, `Esc` opens `d` discard · `s` save to Gmail drafts · `e` keep editing; `Esc` or `enter` discards by default, while an empty draft discards silently.

## Output formats

TOON is the default for agents and pipes. `--json` is the stable opt-in for machine-readable JSON, and `--text` forces human output. Every command in the table accepts these output flags. A listing rendered with `--json` has this shape:

Attachment downloads with `-o -` are the exception: they stream raw bytes to standard output and write status to standard error without TOON or JSON wrapping.

```json
{
  "account": "work",
  "threads": [
    {
      "n": 1,
      "id": "GMAIL_THREAD_ID",
      "subject": "Subject",
      "from": "Sender <sender@example.com>",
      "date": "2026-08-27T01:02:03Z",
      "snippet": "Preview text",
      "unread": true,
      "labels": ["INBOX", "UNREAD"]
    }
  ]
}
```

Filtered listings add `"filter": "NAME"` to their machine output. Filter-driven bulk actions emit one receipt document containing `account`, `action`, `filter`, `matched`, `attempted`, `succeeded`, `failed`, and `ok`. A failed receipt includes its thread ID, HTTP status, and reason, so partial success is visible even when the command exits nonzero:

```json
{
  "account": "work",
  "action": "archive",
  "filter": "github",
  "matched": 2,
  "attempted": 2,
  "succeeded": ["thread-01"],
  "failed": [{"id": "thread-02", "status": 403, "reason": "insufficientPermissions"}],
  "ok": false
}
```

Usage errors with a machine output format also emit one structured error document to standard output and retain exit status 2. With `--json`, the envelope has the form `{"error":{"code":"usage","message":"..."}}`; diagnostic help remains on standard error.

## Configuration

Mailbox reads TOML from `$XDG_CONFIG_HOME/mailbox/config.toml`; when
`XDG_CONFIG_HOME` is unset, the default is `~/.config/mailbox/config.toml`.
Set `MAILBOX_CONFIG` to use a different path. The configuration file must be
a regular file owned by the current user and must not be group- or
world-writable.

```toml
# ~/.config/mailbox/config.toml
default_account = "primary"              # required when more than one account exists
scrub_env = ["ACME_SESSION_FILE"]        # exact names removed from child environments
scrub_env_patterns = ["ACME_*_OAUTH"]    # glob patterns removed from child environments
credential_timeout_secs = 120            # command deadline; the default is 120

[accounts.primary]
# Each class has exactly one source: _credential_env or _credential_cmd.
read_credential_cmd = ["my-token-helper", "--scopes", "gmail.readonly"]
read_interactive = false                 # false by default for a command source
write_credential_cmd = ["my-approver", "--", "mailbox", "__mint", "--env", "ACME_OAUTH_JSON"]
write_interactive = true                 # true by default for a command source
write_label = "Approval required"        # optional text shown while the TUI waits
send_credential_cmd = ["my-send-helper"]
send_interactive = true                  # true by default for a command source
send_label = "hardware key touch"        # optional text shown while the TUI waits
credential_env_passthrough = ["ACME_BROKER_SESSION"]      # shared by this account's credential classes
send_credential_env_passthrough = ["ACME_SEND_SESSION"]   # available only to its send helper

# Instead of either command above, its class can read a value directly:
# read_credential_env = "ACME_OAUTH_JSON"
# write_credential_env = "ACME_WRITE_OAUTH_JSON"
# send_credential_env = "ACME_SEND_OAUTH_JSON"

Each `[accounts.NAME]` table needs a read source. Write and send sources are optional.
For each class, choose exactly one of `_credential_env` and
`_credential_cmd`; an environment source holds either an `authorized_user`
JSON value or a bare access token. A command source is an argv array resolved
when the configuration loads. Its stdout is either a mint object from `__mint`
or a bare token: a bare-token mint has exactly `{"access_token": ..., "expiry":
...}`, while a refreshed JSON value may also include `scope`. A value whose
first character after JSON whitespace (space, tab, carriage return, line feed)
is `{` selects the JSON form, and invalid JSON is an error rather than a
fallback to a bare token. A bare token with leading whitespace is invalid.

| Key | Meaning |
| --- | --- |
| `default_account` | Account selected when neither `--account` nor `MAILBOX_ACCOUNT` is set. It is required when more than one account is configured. |
| `accounts.<name>` | Named account table. Names may contain letters, numbers, hyphens, and underscores. |
| `scrub_env` | Exact environment-variable names removed from every mailbox child process. |
| `scrub_env_patterns` | Shell-style glob patterns for additional names removed from every mailbox child process. |
| `credential_timeout_secs` | Positive command timeout in seconds. The default is 120 seconds. Timeout cancels the credential helper's process group. |
| `read_credential_env`, `write_credential_env`, `send_credential_env` | The environment variable containing an `authorized_user` JSON value or bare token for that class. |
| `read_interactive`, `write_interactive`, `send_interactive` | Applies only to a command source. Read defaults to `false`; write and send default to `true`. Command sources execute from every surface. An interactive source inherits caller standard input only when it is a real terminal; otherwise the helper receives `/dev/null`. |
| `write_label`, `send_label` | Optional label shown by the TUI while a credential command is awaiting approval. |
| `credential_env_passthrough` | Per-account allow-list restored to every credential class for that account after scrubbing. Use it only for genuinely shared helper material. |
| `read_credential_env_passthrough`, `write_credential_env_passthrough`, `send_credential_env_passthrough` | Per-account, class-private allow-lists restored only to that class's credential command. A name cannot appear in the shared list and a class list, or in two class lists. |
| `backend` | For one-shot commands, `"rest"` (the default) calls Gmail's REST API; `"mcp"` calls Google's Gmail MCP server. See [Gmail MCP backend](#gmail-mcp-backend). |
| `addresses` | The account's own email addresses. Required for, and allowed only on, a `backend = "mcp"` account. |

The configured credential helper, not the invoking surface, is responsible for
any approval step.

Mailbox scrubs `MAILBOX_TOKEN`, `MAILBOX_TOKEN_URL`, `MAILBOX_CONFIG`, every
configured credential variable, every class-private passthrough variable, and
the names selected by `scrub_env` and `scrub_env_patterns` from credential-child
environments. A credential command receives only its account's shared
`credential_env_passthrough` values plus its own class-private passthrough
values. No passthrough list can restore a credential variable or an
unconditionally denied value.

Without a configuration file, mailbox provides one implicit `default` account:
read and write use it only with `MAILBOX_TOKEN`; send requires a configured
`send_credential_env` or `send_credential_cmd`.

### Filters

Define named filters with TOML tables. This neutral filter keeps matching GitHub notifications:

```toml
[filters.github]
from = "notifications@github\\.com"
subject = "(?i)ci"
```

Each `[filters.NAME]` table needs at least one rule. Names match `[a-z0-9][a-z0-9-]*`, and rule fields are `from`, `to`, `cc`, `subject`, and `list` (`List-ID`). Rules use Go RE2 syntax and are compiled while configuration loads, so an invalid name, field, or expression is a configuration error.

Rules in one filter must all match one message; a thread matches if any of its messages satisfies those rules. Matching uses decoded, unfolded header values. A value larger than 8 KiB does not match and is never truncated. Filter tables retain declaration order: that order controls `f` in the TUI and is the order used when listing configured filters. An undefined `--filter NAME` is a hard error that names the configured filters; it is never treated as an empty result.

### Gmail MCP backend

An account with `backend = "mcp"` makes every Gmail call of a one-shot command through Google's Gmail MCP server, `https://gmailmcp.googleapis.com/mcp/v1`, and none to `gmail.googleapis.com`. The TUI uses the Gmail REST API for every account, MCP accounts included, with the account's credential commands and classes. The MCP backend keeps the same credential commands and classes as the REST backend (see [Authentication](#authentication)): each command uses the class it uses on REST, so a write command such as `label` makes its reads with the write credential too, and only `send_message` uses the send credential. Each OAuth client must be one Google accepts for MCP calls (an agent-marked client in a project with the Gmail MCP service on).

```toml
[accounts.personal]
backend   = "mcp"
addresses = ["me@example.com", "me@alias.example.com"]  # the account's own addresses
read_credential_cmd = ["my-token-helper", "--scopes", "gmail.readonly"]
```

The MCP server has no profile or send-as read, so `addresses` replaces them: a reply subtracts these addresses from its recipients, and a missing or empty list is a configuration error that names `accounts.<name>.addresses`. Each call is one JSON-RPC `tools/call` POST that declares form elicitation; when Google answers that a person must approve a call (`input_required`), mailbox stops with a message naming the tool and never answers the prompt.

What works: `inbox`, `search`, `read`, `open`, `archive`, `mark`, `label add|rm`, `drafts`, `status` and `send` (compose, `--reply`, `--forward`, `--attach`, `--save-draft`, and the dry run, `--draft` included). What differs or does not work:

| Command or feature | On `backend = "mcp"` |
| --- | --- |
| `attachment` | Refused: the MCP server has no attachment download tool. |
| `trash` | Refused: Google's `trash_thread` asks a person to approve every call. |
| TUI | Uses the REST API (`gmail.googleapis.com`) with the account's credential commands; Tab includes MCP accounts. |
| Listings and `--filter` | A listing reads at most the 5 newest messages of each thread, so a filter can miss a match in an older message. The server gives no `List-ID` header, so a `list` rule never matches. |
| `send --reply` | mailbox reads the replied-to message in raw form to resolve recipients and the refusal rules (R6 included), then sends with `send_message` in the reply's thread, with the previewed `Re:` subject and exactly the previewed `To`, `Cc` and `Bcc`. The reply carries no `In-Reply-To` or `References`: it threads in the sender's own Gmail, but a recipient whose mail app threads by those headers sees a new conversation. The preview shows no threading headers and, like the send output, warns of this. Google gives no raw form of a message with attachments, inline images or other non-body parts: such a reply is refused unless it names its recipients with `--to` or `--cc`. A reply whose resolved `To` is empty is refused, because Google fills the empty `To` of a reply draft. |
| `send --reply --save-draft` | Google appends the quoted original to the draft's body. Like a sent reply, the draft carries no `In-Reply-To` or `References`; its output shows neither and warns of both the quote and their absence. |
| `send --forward` | The raw original is attached as `original.eml`, `application/octet-stream`, so the recipient sees a file attachment rather than an embedded message. It is sent with `send_message`. A forward of a message Google gives no raw form of is refused. A forward saved with `--save-draft` has no thread. |
| `send --attach` | An attached file of a composite type such as `.eml` (`message/*`, `multipart/*`) is sent as `application/octet-stream`, keeping its filename, since Google refuses composite types. The preview and output show the type that is sent. |
| `send --draft --send` | Refused (`draft_send_needs_compose_scope`) before any credential is acquired: Google sends an existing draft only with `gmail.compose` or `gmail.modify`, and the send credential holds `gmail.send`. Send a fresh `mailbox send` instead. The `--draft` dry run works, overrides included, and makes no write; it warns when Google gives no raw form of the draft, which may then hold parts the preview does not show. |

Each MCP request adds its daily request cost (10 for `search_threads` and `list_drafts`, 1 for every other tool), retries included, to a count per account and Pacific date in `mcp-usage.json` under mailbox's state directory: `MAILBOX_STATE_DIR`, else `$XDG_STATE_HOME/mailbox`, else `~/.local/state/mailbox`. Counts are kept for 60 days. `mailbox --account NAME status` prints today's count, and `status --date YYYY-MM-DD` the count of that Pacific date.

## Authentication

> **Breaking change in v0.4.0:** every use other than `MAILBOX_TOKEN` requires
> a configuration file.

Mailbox keeps credentials separate by class:

| Class | Commands | Gmail scope |
| --- | --- | --- |
| Read | `inbox`, `search`, `read`, `open`, `attachment`, `drafts`, `send --draft` dry runs, `status` | `gmail.readonly` |
| Write | `archive`, `trash`, `mark`, `label`, `send --save-draft`, post-send draft deletion (REST only), TUI draft save | `gmail.modify` |
| Send | `send --send`, `send --draft ... --send` (REST only: on `backend = "mcp"` it is refused, because Google sends an existing draft only with `gmail.compose` or `gmail.modify`) | `gmail.send` |

Read and write resolution is `MAILBOX_TOKEN`, then a valid read cache entry (read only), then the configured source. `MAILBOX_TOKEN` is an override for those two classes; if its scope is insufficient for a write, mailbox reports that error rather than trying another source. The read cache stores only expiring tokens. Every entry is bound to its configured source, so changing that source invalidates its cache entry.

Send tokens are resolved only from the configured send source, kept in memory only, and never cached or satisfied by `MAILBOX_TOKEN`.

| Environment variable | Contract |
| --- | --- |
| `MAILBOX_TOKEN` | Bearer token override for both classes. It is never cached. |
| `MAILBOX_CONFIG` | Overrides the configuration-file path. |
| `MAILBOX_ACCOUNT` | Selects a configured account unless `--account` is present. |
| `MAILBOX_CACHE_DIR` | Overrides the read-token cache directory. Cache entries are readable only by the current user. |
| `MAILBOX_TOKEN_URL` | Loopback-only test and debugging override for the token endpoint. It is scrubbed from every child process. |
| `MAILBOX_STATE_DIR` | Overrides the state directory that holds the Gmail MCP request count. |
| `MAILBOX_GMAIL_MCP_URL` | Test and debugging override for the Gmail MCP endpoint. |

When a one-shot command needs an unavailable write credential, it exits with
status 1 and names the configuration key and file:

```text
mailbox: account "primary" has no usable write credential: no credential source configured — accounts.primary.write_credential_cmd (config: /path/to/config.toml)
```

With `--json`, the same condition writes this envelope to standard output:

```json
{"error":{"code":"needs_write_credential","account":"primary","config_key":"accounts.primary.write_credential_cmd","config":"/path/to/config.toml"}}
```

The read analogue uses `needs_read_credential` and the configured read key.

The send analogue uses `needs_send_credential` and the configured send key.

`mailbox __mint --env VAR` is an internal credential-helper child: it refuses
`MAILBOX_TOKEN`, reads only `VAR`, writes nothing to disk, and does not load
configuration. A value whose first character after JSON whitespace (space, tab,
carriage return, line feed) is `{` must be authorized-user JSON and is
refreshed. Any other value must be a valid bare access token, with no leading
or trailing whitespace; it passes through in the strict `{"access_token",
"expiry"}` object with an RFC 3339 expiry 50 minutes after the invocation.
Invalid values produce no mint output.

## Send

`mailbox send` is a dry run by default: it resolves and prints the envelope with the read credential, without touching the send credential. Add `--send` only after inspecting that preview.

Every body source—`--body`, standard input, `--body-file`, and editor compose—is markdown. Mailbox sends it as `multipart/alternative`: a raw markdown `text/plain` leaf and a sanitized rendered `text/html` leaf. Raw HTML is omitted from the HTML leaf. Link and image destinations allow only `https`, `http`, `mailto`, and empty or fragment destinations; other schemes are removed before rendering.

`--attach PATH` is repeatable on compose, reply, and forward sends, including `--save-draft` and `--draft` resume. With one or more attachments, mailbox nests the existing `multipart/alternative` body inside `multipart/mixed`; zero attachments retain the existing MIME shape. The fixed 25,000,000-byte cap measures the final RFC 5322/MIME message, including headers, boundaries, body leaves, forwarded original, and carried or new attachments.

For replies and forwards, `--message` selects the message within the named thread. `--send` requires that pin so the inspected envelope and sent message cannot diverge; without `--message`, a preview selects the newest message.

For replies, mailbox derives recipients from `Reply-To` or `From`, plus the original `To` and `Cc`, then subtracts the account's own addresses from every final `To`, `Cc`, and `Bcc` set before evaluating refusals. The account's own addresses are its profile address and its default send-as address, which is the address Gmail sends from and need not be the profile address. Other send-as addresses (often shared or group addresses), plus-tags and dot variants are not treated as self, so reply-all still addresses them. Comparison is case-insensitive on the addr-spec. When the replied-to message is the account's own, its original `To` recipients become the reply's `To`, even when its `Reply-To` names another of the account's own addresses.

On `backend = "mcp"`, a reply, sent or saved with `--save-draft`, carries no `In-Reply-To` or `References`, so a recipient whose mail app threads by those headers sees a new conversation; its preview shows none and, like the send and `--save-draft` output, warns of this. A forward attaches its original as `original.eml`, `application/octet-stream`. An attached file of a composite type such as `.eml` (`message/*`, `multipart/*`) is sent as `application/octet-stream`, keeping its filename. The account's own addresses are its configured `addresses`. See [Gmail MCP backend](#gmail-mcp-backend).

| Rule | Refusal |
| --- | --- |
| R1 | No recipients remain after resolution. |
| R2 | A reply's recipients contain only the account's own addresses (profile and default send-as) after self-subtraction. |
| R3 | A recipient does not parse as an email address. |
| R4 | A subject or recipient contains a carriage return or line feed. |
| R5 | The message body is empty. |
| R6 | `Reply-To` differs from `From`, unless both are the account's own addresses; provide explicit `--to` or `--cc`. |
| R-A1 | An attachment path cannot be read. |
| R-A2 | An attachment file is empty. |
| R-A3 | The final RFC 5322/MIME message exceeds 25,000,000 bytes. |

`--save-draft` completes the same recipient resolution, refusal checks, and MIME assembly as a send, then creates a Gmail draft instead of transmitting it. It is mutually exclusive with `--send`; reply and forward drafts retain their thread, except that on `backend = "mcp"` a forward draft has no thread, and a reply draft carries no `In-Reply-To` or `References` and gets the quoted original appended by Google.

`mailbox send --draft <draft-id>` resumes a Gmail draft through the same resolver and is a dry run by default. The preview prints the draft's current message ID; `mailbox send --draft <draft-id> --send --message=<id>` pins that ID before sending. A server-side edit changes the ID and refuses with `draft_changed`, including a fresh preview. On decoded send success, mailbox sends through `messages.send` and then deletes the draft. A repeated 401 after reminting is a concrete send credential rejection; only an indeterminate send reports `draft_send_unknown` and leaves the draft intact. On `backend = "mcp"`, the dry run works, but `--send` is refused with `draft_send_needs_compose_scope` before any credential is acquired: Google sends an existing draft only with `gmail.compose` or `gmail.modify`, and the send credential holds `gmail.send`. Send a fresh `mailbox send` instead.

## Drafts

`mailbox drafts [--max N]` lists Gmail drafts newest first with `draft_id`, `thread_id`, recipients, subject, and update time. Draft listing and draft resolution use the read class without an unlock; creating or deleting a draft uses the write class.

Google's scope design makes `gmail.modify` send-capable via `drafts.send`; every holder of a modify credential has this today, independent of mailbox. mailbox never calls `drafts.send` — its transport has no such operation — and transmits resumed drafts only through `messages.send` under the send credential, on the REST backend only: on `backend = "mcp"` it does not send a resumed draft. The credential-level exposure is Google's design and is documented rather than silently accepted.

## Migrating from v0.3.0 and earlier

Move account and credential choices into `config.toml`:

| Previous setting | Configuration equivalent |
| --- | --- |
| `--account` or an account-selection environment variable | Configured account names and `default_account`; use `--account NAME` or `MAILBOX_ACCOUNT` to select one for an invocation. |
| Per-account read credential environment variable | `accounts.<name>.read_credential_env` |
| Token-broker command or its executable-location environment variable | `accounts.<name>.read_credential_cmd` |
| Per-account write credential environment variable | `accounts.<name>.write_credential_cmd` when an approval helper supplies the credential, or `accounts.<name>.write_credential_env` when it is already present. |
| Former re-exec and hosting-detection controls | No direct replacement. Put the required behavior in an explicit credential command. |

Any variable the previous version scrubbed by pattern must now be listed in
`scrub_env` or `scrub_env_patterns`. Mailbox no longer re-executes itself under
a credential manager and no longer auto-detects a hosting environment; model
both behaviors as explicit credential commands in the account configuration.

## License

Apache-2.0 OR MIT
