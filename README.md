# Shared inbox

The service of the extension `com.ctoup.shared-inbox`. It reads a team's mailbox over IMAP, makes a card of each new conversation, and sends by SMTP the answers a person sends from the card. All it changes in the mailbox is a copy of each answer in its Sent folder.

A real extension of Office to read and learn from, written in Go on the kit [`office-ext-go`](https://github.com/cto-up/office-ext-go).

> Note: it is under AGPLv3, and so is what you copy from it. To start an extension under your own license, copy the kit's
> [`examples/hello`](https://github.com/cto-up/office-ext-go/tree/main/examples/hello), under MIT.

## Run it

1. Make a database, and a role with a schema of its own:

   ```sql
   CREATE ROLE ctoup_inbox LOGIN PASSWORD '…' CONNECTION LIMIT 10;
   CREATE DATABASE extensions;
   \c extensions
   CREATE SCHEMA ctoup_inbox AUTHORIZATION ctoup_inbox;
   ALTER ROLE ctoup_inbox IN DATABASE extensions SET search_path = ctoup_inbox;
   ```

2. Start the service:

   ```bash
   OFFICE_URL='http://localhost:7001' OFFICE_EXT_DEV=1 PORT=7101 \
   DATABASE_URL='postgres://ctoup_inbox:…@127.0.0.1:5432/extensions' \
   ENCRYPTION_KEY="$(openssl rand -hex 32)" go run .
   ```

   Check: it stays up, and `ctoup_inbox_installations` exists in its schema.

   > Note: keep the key. Settings written with a lost one cannot be read again.

3. In Office, install **Shared inbox** under **Organization › Extensions**.

On a server: `docker network create extensions`, `docker build -t shared-inbox .`, then `IMAGE=shared-inbox PORT=7101 docker compose up -d`, with the variables below.
Check: `curl http://127.0.0.1:7101/healthz` answers the version of `extension.json`.

## Configure

| Variable | Is |
| --- | --- |
| `OFFICE_URL` | The Offices it answers, separated by commas: `https://acme.office.example` or `https://*.office.example` |
| `DATABASE_URL` | Its own role. It opens 4 connections |
| `ENCRYPTION_KEY` | 64 hexadecimal digits: encrypts the keys and the settings, mailbox password and tokens included |
| `PUBLIC_URL` | Its own address, such as `https://ctoup-inbox.ext.office.example`: needed to sign in with a provider |
| `MICROSOFT_CLIENT_ID`, `MICROSOFT_CLIENT_SECRET` | The application registered at Microsoft. Empty: Microsoft is not offered |
| `MICROSOFT_TENANT` | One organization at Microsoft; `organizations`, for any, when empty |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | The same at Google |
| `PORT` | 8080 when empty |
| `GOMEMLIMIT` | `140MiB` in the image, for a container of 256 MB |

It calls out to mail servers: port 993 to read, 465, or 587 when 465 is closed, to send. To sign in, it calls `login.microsoftonline.com`, `accounts.google.com` and `oauth2.googleapis.com`.

To offer signing in, register an application at each provider, with `<PUBLIC_URL>/oauth/callback` as its return address:

| Provider | Where | Rights |
| --- | --- | --- |
| Microsoft | [Entra admin center](https://entra.microsoft.com), **App registrations**, platform **Web** | Delegated: `IMAP.AccessAsUser.All`, `SMTP.Send`, `offline_access`, `openid`, `email`, `profile` |
| Google | [Google Cloud console](https://console.cloud.google.com), **Google Auth platform**, a **Web application** | `https://mail.google.com/`, `openid`, `.../auth/userinfo.email` |

> Note: Google reviews an application that people outside your own organization use.

## Test

```bash
go test ./...                                              # what needs no database
OFFICE_EXT_TEST_DSN='postgres://role:…@127.0.0.1/db' go test -count=1 ./...
go test -race -skip TestMemory ./...                       # the race detector takes several times the memory
```

> Note: the tests drop every `ctoup_inbox_*` table of that role's schema. Give them a database to throw away.

`testdata/ctoup_inbox_thread.json` is the panel of the card, as Office has it: the tests hold every element to its schemas.

## What it keeps

No text, title, name or address of an email. Each table goes with its installation.

| Table | Holds | Until |
| --- | --- | --- |
| `_installations`, `_deliveries`, `_migrations` | The kit's: key, secret and settings, encrypted; ids of Office's calls | The extension is removed |
| `_sign_ins`, `_connections` | The kit's: the tokens of who signed in, with their address, encrypted; `_connections` stays empty here | 10 minutes when not finished, an hour when not saved, else until the settings no longer use it |
| `_mailboxes` | The mail server's name, the place in the folder, who reads it now, since when it fails, a random salt | The extension is removed |
| `_threads` | The card's id and its `Ref` | A day after the card is deleted, or a year without an email |
| `_messages` | Salted hashes of the email's identifier and of its sender, dates, what became of each file (a code); the same of each answer, before it leaves | As its thread |
| `_answers` | The answer's element, a salted hash of its text and of who gets it, where its sending is, why it was not sent (a code) | As its thread |
| `_sends` | When an answer left | A day |
| `_seen` | A hash of each email read | 30 days |
| `_counts` | How many emails made no card, by day and reason | 90 days |

Logs hold installation ids and the reasons below, never what a server answered.

## Limits

| What | Limit | Over it |
| --- | --- | --- |
| A sign-in | 10 minutes to finish, an hour to save the settings, 50 open at once an installation | "Sign in again" |
| What a provider sends | A code of 4 KiB, a token of 16 KiB, an answer of 64 KiB in 10 seconds | Refused, nothing is kept |
| Emails of one address | 30 an hour, by the time the mailbox took them | Counted; one card a day says it |
| New cards of a mailbox | 300 a day | Counted; one card a day says it |
| One email | 25 MB | The card says its size, without its text |
| Text on a card, in the panel | 20,000 and 100,000 characters | Cut, and it says so |
| Files of an email | 20 on the card, 50 named | Named in the panel, with the reason |
| Panel | 2 MB, 1,000 emails | The oldest leave it, and it says how many |
| An answer | 20,000 characters, one address, plain text | "Not sent", the text is kept |
| Answers of a mailbox | 50 in an hour, 200 in 24 hours | "Not sent", the text is kept |
| An answer that waits for the mail server | 15 hours | "Not sent", the text is kept |
| Cards listed for an agent | 50, and 16 KiB in all | `more` is true |
| An agent's draft | 2,000 characters, Office's limit for a command | Refused, with its size |
| Contents in memory | 2 emails at once, 3 minutes each | The others wait; the slow one is read again later |

## How an email finds its card

- By `In-Reply-To` and `References`, never by its title, **and** only when its sender already wrote in that conversation. Anyone else gets a card of their own, which says that it follows an earlier conversation and that this address did not write in it.
- A card that was deleted, or moved to a board the extension cannot open, is followed by a new one.
- `Ref …` at the end of a card is how the service finds it again when Office's answer was lost: one email never makes two cards.

> Note: anyone can write any sender in an email. Whoever forges the client's address **and** knows an identifier of the conversation still gets in.

## How an answer leaves

1. The panel writes `to_send`. The service takes it only when Office says that a **person** wrote the element last, and when the address on the screen is the one it finds itself: the `Reply-To`, else the sender, of the last email it received.
2. It notes the sending, says `sending`, and speaks to the mail server up to the recipient.
3. It reads the panel again. A text, an address or a writer that changed stops it here.
4. It notes that the email may have left, gives it, notes the answer, and says `sent` or `failed`.

| It stops | Then |
| --- | --- |
| Before 4 | It starts again by itself: nothing left |
| The server answers 4xx, or not at all before it has the whole text | It tries again after 1 minute, then less and less often, until 15 hours |
| The server answers 5xx, or refuses the password or the certificate | `failed`, with the reason |
| In 4, before the server's answer | `failed`, `unknown`: "May not have been sent". Only a person sends it again |

- Office's events may be missing: the panels of the last 3 days are read again every hour, the others every 12 hours.
- An installation still on 1.0.0 only reads: its administrator has not accepted that the service follows the panel.

> Note: the same text of one answer always has the same `Message-ID`, so that a mailbox that gets it twice can tell.

## What an AI agent may ask

| Command | Does | Gives |
| --- | --- | --- |
| `ctoup_inbox_unanswered` | Lists the cards whose last email nobody answered from the card, the oldest first | `{"cards":[{"itemId","since","quoted":{"title"}}],"more"}` |
| `ctoup_inbox_draft_answer` with `text`, on a card | Puts a draft in the panel, in place of an AI agent's draft before it. Nothing is sent: a person selects **Use this draft**, then **Send** | A sentence |

- They are not on the board: people see **New reply** there, and answer in the panel.
- What is under `quoted` is what a stranger wrote.
- The table knows which cards wait; Office, asked with the run's pass, which of them this person opens. A card is found by its `Ref`: one whose description lost it, or that is done, is not listed.

> Note: an answer sent from the mailbox itself is not seen: its card still waits, until it is done.

## How it signs in with a provider

- The kit runs the sign-in and keeps the tokens ([`office-ext-go`](https://github.com/cto-up/office-ext-go)). This service gives the scopes, and signs in with `XOAUTH2`.
- Who signs in has to be the team's address. The servers typed in the form are then not used: a token goes to its provider's servers only.
- A token that a server refuses is renewed once, at once: an access taken back is then known without waiting for the token to end.

> Note: a shared mailbox of Microsoft 365 has no sign-in of its own, so that it cannot be connected this way.

## When a mailbox is not read

It tries again after 20 seconds, then less and less often: every 5 minutes, or every hour when the password or the access is refused. After an hour (10 minutes for those) one card on the board says why. Nothing is lost: it goes on from the last email it handled.

| `reason` in the log | Means |
| --- | --- |
| `login refused`, `no such folder` | The settings are to be corrected; for who signed in, the provider does not allow IMAP for this mailbox |
| `sign in again` | The access was taken back at Microsoft or Google, or ended there |
| `unreachable`, `certificate refused` | The mail server, or its name |
| `too slow` | One email took over 3 minutes |
| `office` | Office is down, or refuses: see `office` for its code |
| `another instance reads it` | During a deploy, or while the settings change |

> Note: a server inside our own network reads as one that does not answer, so that nobody maps it from the settings form.

## License

AGPLv3: see [LICENSE](LICENSE). Copyright (C) 2026 404Ville.
