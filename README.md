[![GitHub license](https://img.shields.io/github/license/dkorunic/e-dnevnik-bot)](https://github.com/dkorunic/e-dnevnik-bot/blob/main/LICENSE)
[![GitHub release](https://img.shields.io/github/release/dkorunic/e-dnevnik-bot)](https://github.com/dkorunic/e-dnevnik-bot/releases/latest)
[![goreleaser](https://github.com/dkorunic/e-dnevnik-bot/actions/workflows/goreleaser.yml/badge.svg)](https://github.com/dkorunic/e-dnevnik-bot/actions/workflows/goreleaser.yml)

![](gopher.png)

## Table of Contents

- [About](#about)
- [Privacy policy](#privacy-policy)
- [Requirements](#requirements)
- [Installation](#installation)
  - [Usage](#usage)
  - [Environment variables](#environment-variables)
  - [Files](#files)
  - [Alert behaviour](#alert-behaviour)
- [Configuration](#configuration)
  - [User](#user-configuration) · [Telegram](#telegram-configuration) · [Discord](#discord-configuration) · [Slack](#slack-configuration) · [Mail/SMTP](#mailsmtp-configuration) · [WhatsApp](#whatsapp-configuration) · [Google Calendar](#google-calendar-configuration) · [CalDAV](#caldav-configuration) · [Webhook](#webhook-configuration) · [Weekly digest](#weekly-exam-digest)
- [HOWTO](#howto)
  - [Systemd](#integration-with-systemd)
  - [Docker](#running-as-a-docker-container)
  - [Docker Compose](#running-using-docker-compose)
  - [Authorizing Google Calendar on a desktop](#authorizing-google-calendar-on-a-desktop)
  - [GitHub Actions](#running-in-github-actions)
  - [Keeping an event archive](#keeping-an-event-archive)

## About

e-Dnevnik bot is a self-hosted service that polls the [CARNet e-Dnevnik](https://ocjene.skole.hr/) portal for one or more AAI/AOSI users (skole.hr) and sends an alert for every new event, as a one-shot run or a daemon.

| Event | Notes |
|---|---|
| Grades | Includes the subject's average once it has two or more numeric grades |
| Exams | Newly scheduled exams, plus a [weekly digest](#weekly-exam-digest) |
| Final grades | End-of-year grades per subject |
| National exams | Results |
| Reading lists | Opt-in: `--readinglist` |
| Absences | Opt-in: `--absences`. Each absent lesson hour, and again when its status changes (pending → excused or unexcused) |
| Notes | Class teacher's note, behaviour, disciplinary measures, activities and class teacher details, whenever one changes (the "nothing recorded" placeholders do not alert) |

Alerts go to every enabled backend:

- [Telegram](https://telegram.org/), [Discord](https://discord.com/), [Slack](https://slack.com/), [WhatsApp](https://www.whatsapp.com/), e-mail (SMTP)
- Any HTTP webhook: [ntfy](https://ntfy.sh/), [Gotify](https://gotify.net/), [Home Assistant](https://www.home-assistant.io/), n8n, Google Chat, Mattermost, Rocket.Chat, …
- [Google Calendar](https://calendar.google.com/) and any [CalDAV](https://en.wikipedia.org/wiki/CalDAV) calendar (Nextcloud, Radicale, Baïkal, Fastmail, iCloud, …): exams only

Credentials stay on the host running the bot.

> [!IMPORTANT]
> Since May 2023 CARNet's firewall blocks non-Croatian IP addresses, including popular cloud and VPS providers (Oracle Cloud, Contabo, AWS, Azure) and GitHub-hosted runners. The bot must run on a host in Croatia.

## Privacy policy

The bot uses Google's Application Programming Interface (API) Services to add school exam events to your Google Calendar.

Use of information received from Google APIs complies with the [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy), including the [Limited Use requirements](https://support.google.com/cloud/answer/9110914#explain-types&zippy=%2Ccould-you-explain-the-limited-use-requirements-from-the-google-api-services-user-data-policy).

Your Google information is used solely to provide the user-facing calendar integration feature. No data is collected, stored remotely, or tracked in any way. All authorization data (e.g. the Google API token) is stored locally alongside the application and never leaves your premises.

## Requirements

- AAI/AOSI credentials from the skole.hr domain
- At least one messaging or calendar backend
- A writable working directory

## Installation

Download a binary from [releases](https://github.com/dkorunic/e-dnevnik-bot/releases) (Linux amd64/arm64/armv6/armv7, macOS universal, Windows amd64) and the [example configuration](https://raw.githubusercontent.com/dkorunic/e-dnevnik-bot/main/.e-dnevnik.toml.example), or use the [Docker image](#running-as-a-docker-container).

Building from source needs Go 1.27+ and [Task](https://taskfile.dev/): `task update-tools && task build`.

### Usage

```shell
NAME
  e-dnevnik-bot

FLAGS
  -v, --verbose                  verbose/debug log level
  -0, --fulldebug                log every scraped event (only with verbose mode)
  -d, --daemon                   enable daemon mode (running as a service)
  -?, --help                     display help
  -t, --test                     send a test event (to check if messaging works)
  -l, --colorlogs                enable colorized console logs
      --version                  display program version
      --readinglist              send reading list alerts
      --exams BOOL               send exam alerts (default: true)
      --nationalexams BOOL       send national exam alerts (default: true)
      --absences                 send absence alerts
      --notes BOOL               send class teacher note, behaviour and activity alerts (default: true)
      --digest BOOL              send weekly exam digest (also needs [digest] enabled) (default: true)
      --driftcheck               check grades against the portal's own averages and warn when the portal changes
  -j, --jitter BOOL              enable slight (up to 10%) jitter for tick intervals (default: true)
  -f, --conffile STRING          configuration file (in TOML) (default: .e-dnevnik.toml)
  -b, --database STRING          alert database file (default: .e-dnevnik.db)
  -g, --calendartoken STRING     Google Calendar token file (default: calendar_token.json)
  -c, --cpuprofile STRING        CPU profile output file
  -m, --memprofile STRING        memory profile output file
      --archive STRING           keep every scraped event in this SQLite file for your own analysis (off when empty)
  -i, --interval DURATION        interval between polls when in daemon mode (default: 1h0m0s)
  -p, --relevance DURATION       maximum relevance period for grade and exam events (0 = unlimited) (default: 720h0m0s)
  -r, --retries UINT             number of retry attempts on error (default: 3)
  -q, --quiethours HH:MM-HH:MM   local time window with no polls in daemon mode, or off (default: 23:00-06:00)
```

| Flag | Behaviour |
|---|---|
| `-0` | Implies `-v`. Writes grades and teachers' notes to the log. |
| `-b` | `.sqlite` is appended to the path: the file on disk is `.e-dnevnik.db.sqlite`. |
| `-i` | Minimum and default `1h`; lower values are raised to it. Maximum one year (`8760h`); higher values are lowered to it. |
| `-j` | ±10% random jitter on the poll interval. |
| `-p` | An older event is recorded as seen and never alerted, so a grade backdated past this period produces no alert. |
| `-q` | Daily window in local time, end exclusive; `off` disables it. A poll due inside the window waits for its end. The first poll after startup always runs, to catch a bad password early; inside the window it logs in and scrapes, but its alerts wait for the next poll. One-shot runs and `-t` ignore it. A window leaving less than one interval per day logs a warning and polls once a day. |
| `-r` | Applies to scraping and delivery. `0` is treated as `1`. |
| `-t` | Sends a test message through every chat backend using a throwaway database, and exits non-zero if a send fails. Calendars accept only exams, so `-t` does not exercise them. |
| `--exams=false`, `--nationalexams=false`, `--notes=false` | Stops those alerts on every backend, calendars included. Events are still recorded as seen, so re-enabling does not replay them. Exams still appear in the digest. |
| `--absences` | Turns absence alerts on; they are off by default. `--absences=true` and `--absences=false` are still accepted. While off, absences are still recorded as seen, so turning them on does not replay the school year. |
| `--digest=false` | Same as `enabled = false` in `[digest]`. |
| `--archive` | Keeps every scraped event in its own SQLite file, without duplicates, for your own queries or an LLM. See [Keeping an event archive](#keeping-an-event-archive). Off by default. |
| `--driftcheck` | Cross-checks each scrape against the portal's own subject averages and table headers, and its absence counts, and reports an absence or notes page it cannot read. A finding on two consecutive scrapes exits non-zero and sends a "🛠️ PROMJENA PORTALA" warning, at most once a week per user. Off by default. |

Exit status is non-zero when a scrape or a send fails.

### Environment variables

| Variable | Effect |
|---|---|
| `TZ` | Local time zone for quiet hours and the digest. Docker defaults to UTC. An unknown zone logs a warning at startup and leaves the time zone unchanged (UTC in Docker). |
| `LOG_LEVEL` | Numeric [zerolog](https://github.com/rs/zerolog) level, `-1` (trace) to `7` (disabled). Ignored with `-v`. |
| `NO_COLOR` | Disables colour with `-l`. |
| `GITHUB_TOKEN` | Authenticates the new-release check. |

`GOMEMLIMIT` is set automatically to 90% of the cgroup or system memory.

### Files

| File | Contents | Created |
|---|---|---|
| `.e-dnevnik.toml` | Passwords and tokens | By you; tightened to `0600` on every load (warns if it cannot) |
| `.e-dnevnik.db.sqlite` | Seen events and delivery queues | `0600` |
| `--archive` file | Every scraped event, kept for your own analysis | `0600`, only with `--archive` |
| `.e-dnevnik.wa.sqlite` | WhatsApp session | `0600`, working directory |
| `calendar_token.json` | Google OAuth2 token | `0600`, working directory (`-g`) |

SQLite keeps `-wal` and `-shm` files next to each database: persist the whole directory, never a single bind-mounted database file. On Windows the `0600` mode restricts nothing, so protect the directory.

The configuration is read once at startup; restart the bot after changing a password or token. The bot rewrites it only to persist a resolved [WhatsApp group](#whatsapp-configuration) or a migrated Telegram chat ID, using a canonical TOML form that **drops comments and key order**. Keep the file read-only to prevent that.

### Alert behaviour

- **First run is silent, per user.** The first successful scrape of a user records events without alerting. Deleting the database re-seeds silently. Absences and notes, added later, get the same silent first run on upgrade, so existing ones do not alert. If either page cannot be fetched or read, that kind of alert is skipped for the cycle and the rest of the scrape continues.
- **Undelivered alerts are queued** per backend and retried on later polls, for up to 30 days. Recipients already reached are not sent a duplicate.
- **Seen events expire after 9000 hours** (about a year).
- **A changed event is a new event.** Editing a grade's note, for example, alerts again.
- **Equal grades alert one by one.** A grade equal in every column to an earlier one of its subject, such as two fives from the same lesson, is marked `Istovjetan upis: 2. put`.
- **With more than one active class, subjects are named `Subject / Class`.** Gaining or finishing a class changes those names without repeating alerts.

## Configuration

TOML, loaded from `.e-dnevnik.toml` or `-f`. Each backend is optional and independent; `[[user]]` and `[[webhook]]` repeat. Invalid configuration aborts startup. An unknown key is ignored with a warning in the log, so look there for typos.

#### User configuration

```toml
[[user]]
username = "ime.prezime@skole.hr"
password = "lozinka"
```

#### Telegram configuration

```toml
[telegram]
token = "telegram_bot_token"
chatids = [ "chat_id", "chat_id2" ]
```

1. [Create a bot](https://core.telegram.org/bots#3-how-do-i-create-a-bot) with BotFather.
2. Message the bot from each receiving account, then read the chat IDs from `https://api.telegram.org/bot<TOKEN>/getUpdates`.

#### Discord configuration

```toml
[discord]
token = "discord_bot_token"
userids = [ "user_id", "user_id2" ]
```

1. [Create a bot](https://discordpy.readthedocs.io/en/stable/discord.html) and invite it to your server. It needs only **Send Messages**.
2. Enable **Developer Mode** in your client to [copy user IDs](https://www.remote.tools/remote-work/how-to-find-discord-id).

#### Slack configuration

```toml
[slack]
token = "xoxb-slack_bot_token"
chatids = [ "chat_id", "chat_id2" ]
```

1. [Create a bot](https://slack.com/help/articles/115005265703-Create-a-bot-for-your-workspace) with the **chat:write** scope.
2. A chat ID is a member ID (profile → **Copy member ID**) or a channel ID.

#### Mail/SMTP configuration

```toml
[mail]
server = "smtp.gmail.com"
port = "587" # 465 uses TLS from the first byte; any other port uses STARTTLS
username = "user.name@gmail.com"
password = "legacy_app_password"
from = "user.name@gmail.com"
subject = "Nova ocjena iz e-Dnevnika"
to = [ "user.name@gmail.com", "user2.name2@gmail.com" ]

# Optional per-event subjects. Missing keys fall back to `subject`, except
# portaldrift, which has its own default.
# Keys: grade, exam, reading, finalgrade, nationalexam, examdigest, portaldrift,
# absence, note.
[mail.subjects]
exam = "Novi ispit u e-Dnevniku"
examdigest = "Tjedni pregled ispita"
```

`from`, `username` and `password` are required. Gmail setup: [SMTP guide](https://support.google.com/a/answer/176600?hl=en).

#### WhatsApp configuration

```toml
[whatsapp]
phonenumber = "+385XXYYYYYYY"
userids = [ "385XXYYYYYYY@s.whatsapp.net", "XXXXXXXXXXXXXXXXXX@g.us" ]
groups = [ "group1", "group2" ]
```

1. With `phonenumber` set, the first run pairs by PIN; without it, by a QR code in an interactive terminal.
2. Keep the WhatsApp mobile app open until the initial sync ends (15–20 minutes). While it runs, the first Ctrl+C or SIGTERM is deferred for at most about 27 minutes; a second one exits and may leave the sync incomplete.
3. `userids` takes personal JIDs (the number with its country code, then `@s.whatsapp.net`) and group JIDs (ending in `@g.us`). A leading `+` is ignored. Alerts for a number without a WhatsApp account are dropped and logged. `groups` takes group names, resolved at startup. If the configuration is writable, each resolved JID moves to `userids`. An unmatched name is logged, retried every poll, reported as a failed run, and has its alerts queued. Prefer `userids`.

#### Google Calendar configuration

```toml
[calendar]
name = "Djeca ispiti"
```

`name` is the target calendar. No Google Cloud setup is needed; OAuth client credentials are built into the bot.

The first run must be interactive: it opens a browser for OAuth2 consent (PKCE, 5-minute limit) and stores `calendar_token.json`.

- **Server over SSH:** the log prints the `ssh -L` command to run on your machine and the URL to open.
- **Docker:** additionally run once with `docker run -it --network host`, because the callback listens on the container's localhost. Replace `<docker-host>` in the printed command with the server's address.
- **No SSH:** see [Authorizing Google Calendar on a desktop](#authorizing-google-calendar-on-a-desktop).

If Google later rejects the token, exams are queued and the log says to delete the file and run interactively once.

#### CalDAV configuration

```toml
[caldav]
url = "https://cloud.example.com/remote.php/dav/calendars/pero/ispiti/"
username = "pero"
password = "app-password"
```

Adds exams as all-day events and can run alongside Google Calendar.

- `url` is the calendar *collection*, not the server root; there is no discovery. Nextcloud: "Copy private link". Radicale: `http://127.0.0.1:5232/<user>/<calendar>/`. Fastmail: Settings → Calendars. iCloud does not show it, so find it with a CalDAV client.
- `https` is required, except to `localhost`, `127.0.0.0/8` or `::1`. A Docker-network hostname over `http` is rejected.
- Redirects are not followed; the log names the target to use instead.
- `-t` does not exercise CalDAV, and credentials are first used on a real exam. Verify the URL and password with a CalDAV client. A `401`/`403`/`404`/`405`/`409` or a redirect queues the exam until the configuration is fixed and the bot restarted.

#### Webhook configuration

```toml
[[webhook]]
url = "https://ntfy.sh/my-secret-topic"
format = "text"

[[webhook]]
url = "https://gotify.example.com/message"
headers = { "X-Gotify-Key" = "AbCdEf123" }

[[webhook]]
url = "http://192.168.1.10:8123/api/webhook/e-dnevnik-secret-id"

[[webhook]]
url = "https://chat.googleapis.com/v1/spaces/AAAA/messages?key=…&token=…"
format = "chat"
```

Every alert is POSTed to each endpoint, at most 12 requests per minute.

- `format = "json"` (default) sends `{"title", "message", "event", "username", "subject", "descriptions", "fields"}`, with `event` one of `grade`, `exam`, `reading`, `finalgrade`, `nationalexam`, `examdigest`, `portaldrift`, `absence`, `note`. `format = "text"` sends the plain-text alert, as ntfy expects. `format = "chat"` sends that alert as `{"text": "…"}`, the body Google Chat, Mattermost and Rocket.Chat incoming webhooks take.
- `headers` are sent verbatim.
- Only `2xx` counts as delivered. `5xx`, `408`, `429` and network errors are retried. Anything else, including a redirect (not followed), queues the alert for the next poll. An unreachable endpoint, or one that answers `5xx` to two alerts in a row, is skipped for the rest of that poll. Other endpoints are unaffected.
- Plain `http` to a non-loopback host logs a warning at startup. Logs show only the scheme and host.

#### Weekly exam digest

```toml
[digest]
enabled = true
day = "sunday" # English weekday name
hour = 18      # 0-23, local time
```

One message per user listing the coming Monday-to-Sunday exams, sent to chat backends and webhooks. On by default, even with no `[digest]` section, when at least one such backend is enabled.

- Sent on the first poll at or after `day` at `hour`. A later poll catches up after a miss, quiet hours or a failed scrape, listing exams from that day on.
- At most one per user per week. A week with no exams sends nothing.
- First start, or an upgrade mid-week, sends the current week's digest immediately.

## HOWTO

### Integration with Systemd

`/etc/systemd/system/e-dnevnik.service`:

```ini
[Unit]
Description=e-Dnevnik daemon
After=network-online.target

[Service]
Type=notify
WatchdogSec=30s
WorkingDirectory=/home/ubuntu/e-dnevnik
ExecStart=/home/ubuntu/e-dnevnik/e-dnevnik-bot --daemon --verbose
Restart=always
RestartSec=2
User=ubuntu
Group=ubuntu

[Install]
WantedBy=multi-user.target
```

```shell
systemctl daemon-reload
systemctl enable --now e-dnevnik
```

### Running as a Docker container

Images for Linux amd64, arm64, armv6 and armv7 are on [Docker Hub](https://hub.docker.com/r/dkorunic/e-dnevnik-bot) and `ghcr.io/dkorunic/e-dnevnik-bot`.

```shell
mkdir ednevnik
curl https://raw.githubusercontent.com/dkorunic/e-dnevnik-bot/main/.e-dnevnik.toml.example \
    --output ednevnik/.e-dnevnik.toml
editor ednevnik/.e-dnevnik.toml

docker run --detach \
    --volume "$(pwd)/ednevnik:/ednevnik" \
    --workdir /ednevnik \
    --env TZ=Europe/Zagreb \
    --restart unless-stopped \
    dkorunic/e-dnevnik-bot \
    --daemon \
    --database /ednevnik/.e-dnevnik.db \
    --conffile /ednevnik/.e-dnevnik.toml
```

`--workdir` is required for WhatsApp and Google Calendar. The image sets none, so without it their files land in the container's `/` and are lost when it is recreated. To recover them from a container started that way:

```bash
docker stop <container>
for f in .e-dnevnik.wa.sqlite .e-dnevnik.wa.sqlite-wal .e-dnevnik.wa.sqlite-shm calendar_token.json; do
    docker cp "<container>:/$f" ednevnik/
done
```

### Running using Docker Compose

```yaml
services:
  ednevnik:
    container_name: e-dnevnik
    image: dkorunic/e-dnevnik-bot:latest
    working_dir: /ednevnik
    command:
      - "--daemon"
      - "--database=/ednevnik/.e-dnevnik.db"
      - "--conffile=/ednevnik/.e-dnevnik.toml"
    environment:
      - TZ=Europe/Zagreb
    volumes:
      - ./ednevnik:/ednevnik
    restart: unless-stopped
```

Create `ednevnik/.e-dnevnik.toml` as in the Docker section, then run `docker compose up -d`.

### Authorizing Google Calendar on a desktop

For a server with neither a browser nor SSH. The token is a portable file. Both the desktop binary and the server image must be v0.45.0 or newer.

1. In an empty directory on your computer, create `token.toml`. The user is a placeholder, because this run does not log in to e-Dnevnik:

   ```toml
   [[user]]
   username = "placeholder@skole.hr"
   password = "placeholder"

   [calendar]
   name = "Djeca ispiti"
   ```

2. Run `./e-dnevnik-bot -t -f token.toml` and approve access in the browser within 5 minutes. Nothing is added to the calendar. If it cannot find your calendar, the token is still saved.
3. Stop the container, or it may overwrite the file. Copy `calendar_token.json` into `ednevnik/` so the container's user can read and write it, then start the container. The file is checked only at startup.
4. Delete both files from your computer. The token grants access to your calendars.

Without `--workdir` or `working_dir`, point to the file with `--calendartoken /ednevnik/calendar_token.json`.

### Running in GitHub Actions

GitHub-hosted runners are outside Croatia and [blocked](#about). A self-hosted runner in Croatia can use the [workflow by Luka Kladaric](https://gist.github.com/allixsenos/f12977de767f32450f435ec2f33b93f0), which renders the configuration from secrets and commits the database back to the repository.

The bot exits non-zero on a failed scrape or send. Run the steps that delete the configuration and commit the database with `if: ${{ !cancelled() }}`: on the commit step alone, a failed run would commit your passwords.

### Keeping an event archive

`--archive events.sqlite` keeps every grade, exam, reading, final grade, national exam, absence and note the bot scrapes, one row each, in a separate SQLite file you can query with `sqlite3`, Datasette or an LLM tool. It holds no passwords, but it does hold children's grades and teachers' notes: treat it like the database and keep it private.

- **It records what the portal shows, not what was alerted.** First-run, already-seen, old and `--exams=false`-style suppressed events are all kept. The first poll after enabling it fills in the current school year; earlier years are no longer on the portal.
- **Nothing is duplicated and nothing expires.** The same grade in a later school year is a separate row, because the date is part of what makes a row unique. A row seen again only updates `last_seen` and, for grades, the subject `average`. When an event changes on the portal (an edited note, an absence that gets excused), the new version becomes a new row and the old one keeps its last `last_seen`, so rows whose `last_seen` is older than the latest for the same user and `code` are history (per code, because an absence or notes page the portal fails to serve is skipped for that poll while grades are still written).
- A user whose scrape failed is not written that poll. Writing the archive never delays or blocks alerts: an error is logged and the next poll writes the same rows.
- Deleting the file starts it over; it is independent of `.e-dnevnik.db.sqlite`.

| Column | Contents |
|---|---|
| `username` | The `[[user]]` the event belongs to |
| `code` | `grade`, `exam`, `reading`, `finalgrade`, `nationalexam`, `absence` or `note` |
| `subject`, `class` | Subject without the `/ Class` suffix, and the class when known. Final grades and notes keep the suffix and leave `class` empty |
| `event_date` | `YYYY-MM-DD`, or NULL when the portal gives no date (notes). Grade and reading dates have no year on the portal: September to December is the year the school year of the first sighting began, January to August the next |
| `fields` | JSON array of `[label, value]` pairs, as in the alert |
| `average` | The subject's average when last seen (grades only) |
| `first_seen`, `last_seen` | UTC, `YYYY-MM-DDTHH:MM:SSZ` |

Read it with `sqlite3 -readonly -safe` (SQLite 3.37 or later): `-readonly` refuses writes, and `-safe` refuses `ATTACH`, `.shell` and other commands that reach outside the file. Both are safe while the bot is running. In Docker, pass a path inside the volume (`--archive /ednevnik/events.sqlite`). With Docker Desktop on macOS or Windows, the bot runs in a Linux VM and SQLite cannot share its write-ahead log with the host, so query a copy: stop the container, copy `events.sqlite` and its `-wal` file out of `ednevnik/`, and start it again.

```sh
# Upcoming exams
sqlite3 -readonly -safe -json events.sqlite "SELECT username, subject, event_date, fields FROM events
  WHERE code = 'exam' AND event_date >= date('now') ORDER BY event_date"

# This school year's grades in one subject, with labels
sqlite3 -readonly -safe events.sqlite "SELECT event_date, j.value->>0, j.value->>1 FROM events, json_each(fields) j
  WHERE code = 'grade' AND subject = 'Matematika' ORDER BY event_date"

# Only what the portal shows now: drop rows superseded by a later version
sqlite3 -readonly -safe -json events.sqlite "SELECT * FROM events e WHERE last_seen =
  (SELECT max(last_seen) FROM events WHERE username = e.username AND code = e.code)"
```

#### Using the archive with an LLM

An assistant that can run shell commands (Claude Code, Codex CLI, Gemini CLI and the like) can query the file directly. Allow it only the `sqlite3 -readonly -safe events.sqlite` command and start the session with something like:

```text
events.sqlite holds my children's school records from e-Dnevnik. Query it only with
`sqlite3 -readonly -safe -json events.sqlite "<SELECT …>"`. Table events: username
(child), code (grade, exam, reading, finalgrade, nationalexam, absence, note), subject,
class, event_date (YYYY-MM-DD or NULL), fields (JSON array of [label, value] pairs,
labels in Croatian), average (subject average, grades only), first_seen, last_seen
(UTC). A row whose last_seen is older than the latest for the same username and code
is a superseded version. Grades are 1-5. Example: which exams are coming up in the next
two weeks, and what has each child scored in those subjects so far?
```

For a chat-only assistant, export a file and upload it:

```sh
sqlite3 -readonly -safe -json events.sqlite "SELECT username, code, subject, event_date, fields, average
  FROM events ORDER BY username, event_date" > events.json
```

Either way, the rows go to the assistant's provider: names, grades, absences and teachers' notes about your children. Check that provider's data-retention and training settings first, or use a local model.
