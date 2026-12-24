# Family sync server

A small self-hosted server that can replace the shared Google Drive folder the
app syncs through. It's a "dumb mailbox": phones drop encrypted change files
in and pick up each other's. It never has the family key, so it can't read the
shopping list, board or anything else it stores. Differences from Drive:

- **Instant updates.** Phones keep a live connection open and hear about a
  change the moment it's uploaded, instead of every 15 minutes.
- **No Google sign-in.** Phones use the server address and a family token.
- **Your hardware.** Runs on a Raspberry Pi (any model; Pi 3/4/5 recommended)
  or a Linux VPS. One small program, about 10 MB of memory.

The calendar stays on Google Calendar. **The app doesn't use this server yet**;
this is for testing it on its own first.

## Install

Pick one. Both run the server on port 8080.

### Option A: Docker (any Pi with Docker)

```sh
git clone https://github.com/TimMahood/MahoodFamily.git
cd MahoodFamily/server
docker compose up -d            # builds the image the first time, a few minutes on a Pi
docker compose exec familysync /familysync add-family Mahood
```

The last command prints the **family token**. Copy it; it's only shown once.
Files live in the `familysync-data` Docker volume.

A prebuilt image (arm64, armv7, amd64) is also published as
`ghcr.io/timmahood/mahoodfamily-sync` when the "Sync server" GitHub Action is
run by hand. To use it, swap `build: .` for that `image:` line in
`docker-compose.yml`. The first time, the package may need making public under
GitHub > Packages > mahoodfamily-sync > Package settings, or run
`docker login ghcr.io` on the Pi.

### Option B: .deb package (Raspberry Pi OS, Debian, Ubuntu)

Get the `.deb` from the repo's Releases page (the "Sync server ... (not an app
update)" pre-release), or from the `familysync-debs` artifact of a "Sync
server" Action run. Use `arm64` for 64-bit Raspberry Pi OS, `armhf` for 32-bit
(check with `dpkg --print-architecture`), `amd64` for a normal PC or VPS.

```sh
sudo apt install ./familysync_1.0.X_arm64.deb
sudo familysync add-family Mahood
```

It runs as a systemd service (`familysync`) under its own user, starts on boot,
and keeps files in `/var/lib/familysync`. Settings are in
`/etc/default/familysync`. Useful commands:

```sh
sudo systemctl status familysync
sudo journalctl -u familysync -f
sudo apt remove familysync         # keeps the data;  apt purge  deletes it
```

## Test it

From the Pi itself or any other machine with the `familysync` program (the
Docker image has it too):

```sh
familysync check http://raspberrypi.local:8080 fam_xxxxxxxx...
# with Docker:
docker compose exec familysync /familysync check http://localhost:8080 fam_xxxxxxxx...
```

It acts like two phones: one listens for live updates, the other encrypts a
test change the same way the app does and uploads it, then the first downloads
and decrypts it. Expected output:

```
  ✓ server is reachable
  ✓ token works for family "Mahood" (server 1.0.X, 0 files stored, 0 B)
  ✓ live update stream is open
  ✓ uploaded an encrypted test change (188 bytes, file #1)
  ✓ live update arrived after 4ms
  ✓ file list shows it
  ✓ downloaded and decrypted it: contents match
  ✓ a wrong token is refused

All good. The server is ready for the app.
```

Test files are called `check-*.bin`; the app ignores them. You can also open
`http://raspberrypi.local:8080/` in a browser to see that it's running, or try
the API with curl:

```sh
T=fam_xxxxxxxx...
curl -H "Authorization: Bearer $T" http://raspberrypi.local:8080/v1/family
curl -N -H "Authorization: Bearer $T" http://raspberrypi.local:8080/v1/events    # leave running...
curl -H "Authorization: Bearer $T" --data-binary "hello" "http://raspberrypi.local:8080/v1/files?name=check-curl.bin"   # ...and it shows up
```

## Managing families

Each family (or wider-family circle later) has its own token and its own
separate files.

```sh
familysync add-family Grandparents
familysync families                  # list, with file counts and sizes
familysync reset-token Mahood        # new token; phones on the old one stop syncing
familysync remove-family Grandparents
```

Use `sudo` with the .deb, or `docker compose exec familysync /familysync ...`
with Docker. Changes apply straight away without a restart.

## Reaching it from outside the home

On the home Wi-Fi, `http://<pi address>:8080` is enough. Everything stored is
already encrypted, though the token itself travels in plain text, so use HTTPS
if phones should sync from outside. Ways to do that:

1. **Built-in HTTPS.** Get a domain name (or a free dynamic DNS name such as
   DuckDNS) pointing at your home IP, forward ports 80 and 443 on the router to
   the Pi, and set `FAMILYSYNC_DOMAIN=sync.example.com` (in
   `/etc/default/familysync`, or in `docker-compose.yml` along with the two
   port lines there). The server gets and renews a Let's Encrypt certificate
   itself.
2. **Tailscale** (free for personal use) on the Pi and the phones: no router
   changes, and the server stays private to your devices.
3. Behind an existing reverse proxy (Caddy, nginx): proxy to port 8080. For
   nginx, turn off buffering for `/v1/events` so live updates aren't delayed.

## Settings

| Environment variable       | Default               | Meaning |
|----------------------------|-----------------------|---------|
| `FAMILYSYNC_DATA`          | `/var/lib/familysync` (`/data` in Docker) | where files are kept |
| `FAMILYSYNC_ADDR`          | `:8080`               | plain HTTP listen address |
| `FAMILYSYNC_DOMAIN`        | (none)                | turns on automatic HTTPS on 443/80 |
| `FAMILYSYNC_EMAIL`         | (none)                | contact for Let's Encrypt |
| `FAMILYSYNC_MAX_UPLOAD_MB` | `16`                  | largest single file |
| `FAMILYSYNC_QUOTA_MB`      | `2048`                | most one family can store (0 = no limit) |
| `FAMILYSYNC_LOG_REQUESTS`  | `false`               | log each request (never logs tokens) |

## API (for the app)

Every `/v1` call needs `Authorization: Bearer <family token>`.

| Call | Does |
|------|------|
| `GET /v1/family` | family name, file count, bytes, latest file number |
| `POST /v1/files?name=ops-<device>-<time>.bin` | upload encrypted bytes (the body); returns `{seq,id,name,size,at}` |
| `GET /v1/files?after=<seq>` | files newer than `seq`, oldest first: `{files:[...], latest, more}` |
| `GET /v1/files/<id>` | download a file's bytes |
| `GET /v1/events?after=<seq>` | Server-Sent Events: one `file` event per new upload, `id:` = seq; replays anything after `seq` (or `Last-Event-ID`) first; `: ping` every 25 s |
| `GET /healthz` | `ok` (no token) |

File numbers (`seq`) only go up, so a phone just remembers the last one it
processed. Files are never changed or deleted by the server.

## Development

```sh
cd server
go test ./...
go run . serve -data /tmp/fs -addr :8080
packaging/deb/build-deb.sh 1.0.0 arm64     # -> dist/familysync_1.0.0_arm64.deb
```
