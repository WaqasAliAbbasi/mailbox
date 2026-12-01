# mailbox

The owner's iCloud Mail as an MCP server for Claude: search, read, save drafts, move and flag. It can't send mail
and can't permanently delete anything.

```
Claude ──/mcp + warden token──► mailbox ──IMAP (app-specific password)──► imap.mail.me.com
```

## Tools

| Tool | Does | Scope |
|---|---|---|
| `mail_folders` | folders with message/unread counts and their roles | `mailbox:read` |
| `mail_search` | one folder or all of them (but Trash and Junk), newest first, by text/from/to/subject/dates/unread/flagged | `mailbox:read` |
| `mail_read` | headers, body as text (HTML converted), attachment names and sizes | `mailbox:read` |
| `mail_draft` | a plain-text draft in Drafts, optionally threaded as a reply; returns who it's addressed to | `mailbox:write` |
| `mail_move` | one message to another folder (Trash is the nearest thing to delete) | `mailbox:write` |
| `mail_flag` | read/unread, flagged/unflagged | `mailbox:write` |

## Why it's built this way

- **No sending, no delete.** A prompt injection in an email can at worst leave a draft for the owner to review, or
  move a message to Trash, which iCloud keeps for 30 days. iCloud has no IMAP MOVE, so `mail_move` copies, then
  deletes only that UID (UID EXPUNGE), each step only after the last succeeded: a failed copy leaves the message
  where it was, and nothing else marked deleted in the folder is ever expunged.
- **Reading never changes anything.** Folders are opened read-only and bodies fetched with `BODY.PEEK`, so a
  message Claude reads stays unread.
- **Stateless.** No database, no sessions: each tool call opens its own IMAP connection (30 s limit) and logs out.
  Message ids are `<uidvalidity>:<uid>:<folder>`, so a stale id fails instead of pointing at another message.
- **Auth is warden's.** Every `/mcp` request carries a warden access token, an EdDSA JWT checked offline against
  warden's `/jwks.json`: `typ` at+jwt, `iss` = `WARDEN_URL`, `aud` = `PUBLIC_URL/mcp`. `mailbox:read` is needed
  for any call, `mailbox:write` for drafts, moves and flags.
- **Email text is untrusted.** Tool results label it as written by the sender, and the server instructions tell
  Claude not to act on it. HTML is reduced to text with link targets dropped, and so is text the reader never sees
  (`display:none`, zero size or opacity, `hidden`), where instructions aimed at an AI usually hide.
- **Every tool call is logged**, as JSON on stdout: who, which tool, what it touched (ids, folders, recipients'
  domains) and whether it worked. Never search terms, subjects or bodies.
- **At most 2 IMAP connections at a time.** iCloud allows only a few per account, and Mail on the owner's devices
  needs them too.

## iCloud's IMAP, as found

- No MOVE (see above), no SPECIAL-USE: only Trash and Sent are marked, so Drafts, Junk and Archive go by name.
- UIDPLUS, LIST-STATUS and SORT are announced only after login, so capabilities are re-read then.
- SORT is advertised but ignores the sort key. Results are ordered by INTERNALDATE, fetched for every match and
  sorted here: iCloud kept the original dates on imported mail, and it's 5× cheaper than the Date header.

## Config

| Env | |
|---|---|
| `PUBLIC_URL` | this server's origin (https, or http on localhost) |
| `WARDEN_URL` | warden's origin, the tokens' issuer |
| `IMAP_USERNAME` | the iCloud address, also the From of drafts (secret) |
| `IMAP_PASSWORD` | an app-specific password from appleid.apple.com (secret) |
| `TIMEZONE` | for displayed dates; default UTC |
| `IMAP_ADDRESS`, `PORT` | default `imap.mail.me.com:993`, `3000` |

## Develop

```sh
go vet ./... && go test -race ./...   # CI runs these plus a gofmt check
```

Deploys on push to `main` through hub (`hub.yml`, `.github/workflows/deploy.yml`). Secrets live in
`secrets.enc.env` (sops, see `secrets.enc.env.example`).
