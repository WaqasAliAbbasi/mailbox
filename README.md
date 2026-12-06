# mailbox

The owner's iCloud Mail as an MCP server for Claude: search, read, save drafts, move and flag. It can't send mail
and can't permanently delete anything.

![Claude connects to mailbox over MCP and mailbox to iCloud Mail over IMAP; its tools can read, draft, move and flag, but not send or delete.](docs/cover.png)

```
Claude ──/mcp + warden token──► mailbox ──IMAP (app-specific password)──► imap.mail.me.com
```

## Tools

| Tool | Does | Scope |
|---|---|---|
| `mail_folders` | folders with message/unread counts and their roles | `mailbox:read` |
| `mail_search` | one folder or all of them (but Trash and Junk), newest first, by text/from/to/subject/dates/unread/flagged | `mailbox:read` |
| `mail_read` | headers, body as text (HTML converted), attachments by index, name and size | `mailbox:read` |
| `mail_attachment` | one attachment: images to look at; PDF, Word, Excel, PowerPoint, calendar, text, HTML and forwarded mail as text, a page at a time | `mailbox:read` |
| `mail_draft` | a plain-text draft in Drafts, optionally a reply (see below); returns who it's addressed to | `mailbox:write` |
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
  (`display:none`, zero size or opacity, 1px fonts, far off-screen, `hidden`, classes and ids the message's own
  stylesheet hides), where instructions aimed at an AI usually hide. Errors never quote a message or attachment: they
  carry no untrusted label, so a parser's message or a file's name stays out of them.
- **Every tool call is logged**, as JSON on stdout: who, which tool, what it touched (ids, folders, recipients'
  domains) and whether it worked. Never search terms, subjects or bodies.
- **At most 2 IMAP connections at a time.** iCloud allows only a few per account, and Mail on the owner's devices
  needs them too.

## Replies, as Mail writes them

A draft with `reply_to` is built the way Mail's Reply builds one, so it reads the same to the recipient:

- threaded with `In-Reply-To` and `References` (the parent's `In-Reply-To` when it has no `References`);
- addressed, unless `to` is given, to the original's `Reply-To`, else its sender; for a message the owner sent, to
  its recipients;
- recipients given as a bare address get the name the original used for them (`GiveWell <info@givewell.org>`);
- the original quoted under the reply: `On 18 Nov 2026, at 10:06 AM, GiveWell <info@givewell.org> wrote:`, then its
  text with `> ` before each line;
- `Re: ` before the subject, unless it's there already; From with `FROM_NAME`; Date in `TIMEZONE`.

Mail quotes in HTML (a blue bar); these drafts are plain text, which Mail shows with the same bar.

## iCloud's IMAP, as found

- No MOVE (see above), no SPECIAL-USE: only Trash and Sent are marked, so Drafts, Junk and Archive go by name.
- UIDPLUS, LIST-STATUS and SORT are announced only after login, so capabilities are re-read then.
- SEARCH TEXT and SUBJECT match each word separately and loosely (`change email` finds "Email address changed"),
  not the substring RFC 3501 asks for. The tool descriptions tell Claude so.
- SINCE and BEFORE take UTC days. The user's days are in `TIMEZONE`, so IMAP is asked for a day more each way and the
  results are trimmed to the exact span by INTERNALDATE.
- SORT is advertised but ignores the sort key. Results are ordered by INTERNALDATE, fetched for every match and
  sorted here: iCloud kept the original dates on imported mail, and it's 5× cheaper than the Date header.

## Mail as found

Real mail that a straightforward parser got wrong, each with a test:

- Apple Mail splits the text around attachments into several `text/plain` parts; all of them are the body.
- `format=flowed` (RFC 3676) bodies are unwrapped, so sentences aren't broken mid-line; bodies always use `\n`.
- Labels ISO-8859-1 and ASCII are decoded as Windows-1252, as browsers and Mail do (curly quotes from Outlook and
  Salesforce). Search results decode every charset `mail_read` does (ISO-2022-JP subjects were left as `=?…?=`).
- Email templates set `font-size:0` on layout cells and size the text inside again: only text still at size zero
  counts as hidden. The HTML is parsed as a tree, as a browser would.
- Message-IDs a strict parser rejects (a colon in the domain, no angle brackets) are kept, so replies still thread.
- Text parts that aren't the body (a `text/calendar` invitation) are listed with the attachments; an attachment's
  name comes from `Content-Type` when `Content-Disposition` has none.

## Attachments

`mail_attachment` decides what a file is from its first bytes, not its label (mail calls PDFs
`application/octet-stream` and even `application/zip`), then:

- **Images** go to Claude as images: as they are when under 3 MB and 1568 px, else scaled to 1568 px on the long
  side as JPEG (transparency on white). The header's dimensions are checked before decoding, and one image is decoded
  at a time within 48 MB, counted at what the decoder really holds (8 bytes a pixel for 16-bit PNG; a progressive
  JPEG's coefficients too), so a decompression bomb can't take the 128 MB container down.
- **PDF** text comes from `ledongthuc/pdf`, page by page, in a process of its own (the binary run as
  `/mailbox pdf-text`, with no environment): the reader can loop forever on a page tree that contains itself, overflow
  its stack, or inflate a stream without limit. That process ends after 20 s or past 64 MB, and is the one the kernel
  kills first if memory runs short; the server carries on. A scan has no text layer and says so; a few PDFs this reader
  can't parse (about 1 in 30 of the owner's) fail with a plain error.
- **Word, Excel, PowerPoint** (`.docx`, `.xlsx`, `.pptx`) are zips of XML, read with the standard library: paragraph
  text; each sheet as tab-separated rows (dates stay Excel day numbers); each slide's text. At most 20 MB is inflated,
  against zip bombs, and a spreadsheet's text stops at 20 MB too: read a token at a time, since a few bytes can stand
  for far more (a cell in column XFD pads its row with 16,383 tabs).
- **Calendar, text, CSV, HTML, forwarded mail** come back as text, the HTML through the same converter as bodies.
- **Not read:** zip archives, old `.doc`, e-books.

Text comes in pages of `max_chars` with a `next_start`, and control characters become `�` (Stripe's invoices turn
the hyphen in invoice numbers into NUL: better visibly missing than silently gone).

## Config

| Env | |
|---|---|
| `PUBLIC_URL` | this server's origin (https, or http on localhost) |
| `WARDEN_URL` | warden's origin, the tokens' issuer |
| `IMAP_USERNAME` | the iCloud address, also the From of drafts (secret) |
| `IMAP_PASSWORD` | an app-specific password from appleid.apple.com (secret) |
| `TIMEZONE` | for displayed dates and the Date of drafts; default UTC |
| `FROM_NAME` | the display name on drafts' From, e.g. `Ann Example`; default none |
| `IMAP_ADDRESS`, `PORT` | default `imap.mail.me.com:993`, `3000` |

## Develop

```sh
go vet ./... && go test -race ./...   # CI runs these plus a gofmt check
```

Deploys on push to `main` through hub (`hub.yml`, `.github/workflows/deploy.yml`). Secrets live in
`secrets.enc.env` (sops, see `secrets.enc.env.example`).
