# <img src="docs/screenshots/social-preview.png" alt="TheBar: where all your containers meet" width="100%">

Where all your containers meet. A fast, simple overview of the Docker services on a homelab host: one card per app, click the logo to open its web UI, with live stats and the usual container controls under the hood.

![TheBar dashboard: groups, cards with live stats, update and config hints](docs/screenshots/dashboard.png)

- **Bookmarks first.** Every app with a web UI gets a card; click the logo to open it in a new tab. Links are detected from published ports, host networking and Nginx Proxy Manager domains, and can be overridden per card.
- **Nicknames.** "Movies" instead of "radarr". Common apps get a suggestion, every card can be renamed, and the real name stays underneath.
- **Groups.** Compose projects become collapsible groups automatically. Helpers (databases, caches, exporters) fold into the card of the app they belong to. Similar one-off containers (`name-2024-01-01`, …) collapse into a single card. Arrange everything like a phone home screen: drag a card onto another to make a group, into a group to add it, or between cards to reorder (long-press on touch). Groups move by their header, rename with the pencil, and disappear when empty.
- **Live stats.** Status, health, uptime, CPU, RAM, network, disk, with sparklines on the card and charts in the detail view.
- **Controls.** Start, stop, restart (per card, per container or per stack), live logs.
- **Config editor.** Edit a stack's `docker-compose.yml` and `.env` in the browser. Every save is validated with `docker compose config` and backed up first. TheBar shows which services still run the old config, and "Apply" recreates exactly those.
- **Type to launch.** Start typing anywhere, then press Enter to open the top match.
- **Updates.** Shows when the registry has a newer image, or when a newer image was pulled but the container wasn't recreated. One click runs pull & recreate. Services you choose can [update themselves](#updates) at night; that is off by default.
- **Problem detection.** Restart loops, OOM kills, crashes and unhealthy containers turn the card red with the reason.
- **Host strip.** CPU, RAM, disks, network, uptime and container count.
- **Ports.** Lists what's listening on the host and finds a free port for the next service.
- **Grafana links.** Each card links to Grafana for the container (configurable template).

## Screenshots

Made-up demo data from a fake Docker host (see Development).

**An open card:** live charts, start/stop/restart, logs, config.

![An open card with live charts](docs/screenshots/card.png)

**The compose editor:** validated before saving, with a prompt to apply the change.

![The compose editor](docs/screenshots/editor.png)

**On a phone:**

<img src="docs/screenshots/phone.png" width="320" alt="TheBar on a phone">

## Running it

```sh
git clone https://github.com/RufftaMan/TheBar.git && cd TheBar
cp .env.example .env                    # optional: adjust the listen address, disks…
THEBAR_VERSION=$(git describe --tags --always --dirty 2>/dev/null) docker compose up -d --build
```

The `THEBAR_VERSION=…` part stamps the build with the current commit, so Settings and the log show which version is running (a plain `docker compose up -d --build` works too, it just says `dev`). Use the same command to update after a `git pull`.

Open `http://<ip of your server>:8800`. The first time, TheBar asks you to **choose a password**; that's the whole setup.

- First-time setup only works from your local network, with TheBar opened directly by its IP address (or a name like `server.local`), not through a reverse proxy. That keeps strangers from claiming a fresh install. Another name can be allowed with `THEBAR_ALLOWED_HOSTS`.
- Change the password later in **Settings**. Doing so logs out all other devices. **Log out everywhere**, next to **Log out**, does the same without a new password.
- Forgot it? On the server: `docker exec -it thebar thebar passwd`. This also works instead of the web setup.
- Prefer a config file? Set `THEBAR_PASSWORD` in `.env`; the settings page then shows it as managed there.

### Mounts

TheBar runs with host networking and needs:

| Mount | Why |
|---|---|
| `/var/run/docker.sock` | Docker API |
| `./data:/data` | layout, password hash, session key, icon cache, compose backups, update settings and history |
| your compose files, **at the same path** as on the host | config editor, stack actions. Same path so relative paths inside compose files keep working |
| disks (read-only) | only for the usage bars in the header |

`docker-compose.yml` mounts `/opt`, where many people keep their stacks. Compose projects elsewhere, and your disks, go into `docker-compose.override.yml`: copy [docker-compose.override.example.yml](docker-compose.override.example.yml) and edit it. Docker Compose merges it in automatically, and git ignores it.

### Settings (`.env`)

| Variable | Default | |
|---|---|---|
| `THEBAR_LISTEN` | `0.0.0.0:8800` | `0.0.0.0` means IPv4 only. Use a LAN IP to bind to one interface |
| `THEBAR_DISKS` | `System=/opt` | `Label=/path,…` for the header. A trailing `?` (`USB=/mnt/usb?`) hides the bar while nothing is mounted there |
| `THEBAR_PASSWORD` | – | set the password here instead of in the browser (plain text; then it can't be changed in the app) |
| `THEBAR_ALLOWED_HOSTS` | – | extra host names accepted during first-time setup |
| `THEBAR_AUTH` | – | `off` disables the login. Don't |
| `THEBAR_NPM_DIR` | auto | Nginx Proxy Manager's `nginx/proxy_host` folder |

Per-container labels also work:

- `thebar.icon=<dashboard-icons slug or URL>`: the card's logo.
- `thebar.update=off|notify|auto`: the default for [updates](#updates) of this service.
- `thebar.port=<port>`: the port of the web UI. Containers on host networking publish no ports, so TheBar uses the ports the image declares (`EXPOSE`) that something is really listening on beyond loopback (a listener bound only to `127.0.0.1` or `::1` is treated as a sidecar API, not a web UI). For apps known by name it knows the usual port. If neither works, or the web UI really listens on loopback only (say, behind a reverse proxy), set this label, or enter a link in the card's settings.

## Updates

TheBar looks for newer images every 12 hours. What happens then is set per compose service, under **Settings** on its card:

| | |
|---|---|
| **Off** | no update hint, never updated automatically |
| **Notify only** (default) | an update badge; you press **Update** |
| **Update automatically** | also installed by itself, once automatic updates are switched on |

A label in the compose file sets the default, and the web page can override it:

```yaml
services:
  web:
    image: nginx:1
    labels:
      thebar.update: auto
```

Only the label in the compose file counts. The same label baked into an image is ignored, so an image can't opt itself in.

**Automatic updates** run code that nobody has looked at. Read [what that risks](SECURITY.md#automatic-updates) before switching them on in TheBar's **Settings**. There you also set:

- a **time window** (default 03:00 to 05:00, in TheBar's time; the same start and end means any time). Each service is tried at most once per window.
- a **waiting time** (default 3 days): how long a new image must have been the newest one, counted from when TheBar first saw it. A newer image starts the wait again, so a service whose image is rebuilt more often than that keeps waiting; its card says so.

TheBar only updates through the compose project: `docker compose pull`, then `up -d` for that service (automatic updates add `--no-deps`). It never rebuilds a container from its running settings. It won't update a service automatically, and the card says why, when:

- its compose or env files can't be found (mount them at the same path, see [Mounts](#mounts)) or read, or no longer list the service
- the compose file has changes that aren't applied yet
- the image is built locally or pinned to a digest, or `pull_policy` is `never` or `build`
- it isn't running
- another service or container uses its network (`network_mode: service:…` or `container:…`); an ordinary shared Docker network is fine
- it is TheBar itself
- a container in the project has Compose's env file label from its image rather than from Compose, which would let the image choose your `${…}` values. **Update** and **Apply** are then refused for the whole project

The **Update** button still works for most of these, so read the reason before pressing it. It can't update TheBar, a service whose files are missing, or a project with such a label.

### What happens during an update

1. The **before** command runs, if you set one. If it fails, nothing is updated.
2. Pull, then `up -d`.
3. The container must stay running for 30 seconds, and be healthy if it has a health check, within 5 minutes.
4. The **after** command runs, if you set one, also when the update failed (but not when the before command did). If it fails, the update is marked failed.
5. The result goes into the history in **Settings**.

Updates run one at a time, and while one runs you can't start, stop or edit that project. An image that was installed and then failed isn't tried again automatically. After a failed pull or before command, TheBar tries again in the next window.

**There is no automatic rollback**, because the new version may already have converted the app's data. The replaced image is kept, one per service, as `thebar-previous/<project>-<service>-<id>:previous` (`docker image ls --filter reference='thebar-previous/*'`). To go back, set the service to **Notify only**, change its `image:` line to that name and apply. Restore the app's data from your own backup if it needs that. `docker image prune` leaves these images alone; `docker image prune -a` removes the unused ones.

### Before and after commands

Set them per service, under **Settings** on its card. They run for automatic updates and for the **Update** button, for example to dump a database first:

```sh
docker exec my-db pg_dumpall -U postgres > /opt/my-app/backup.sql
```

They run with `sh` **inside TheBar's container, as root**, not on the host and not in the app's container. From there they reach:

- the Docker socket, so `docker` and `docker compose`, and through them the whole host
- the folders mounted into TheBar (your compose projects) and its data folder
- the host's network, including services that only listen on `127.0.0.1`

Only what's in TheBar's image is installed (busybox tools and the Docker CLI). `UPDATE_PROJECT`, `UPDATE_SERVICE` and `UPDATE_IMAGE` are set, and the after command also gets `UPDATE_OK` (`1` or `0`). Each command may take 10 minutes; then it is killed and counts as failed. A process started with `docker exec` runs in the other container and may carry on after that.

## Security

**TheBar has the keys to your host.** It can start, stop and recreate every container, and edit compose files; with access to the Docker socket, that is as good as root on the machine. Treat the password accordingly, and keep TheBar on your local network. Don't expose it to the internet, not even behind its password. If you want remote access, use a VPN such as WireGuard or Tailscale, or put it behind something that does real authentication, plus HTTPS.

What's in place:

- One shared password, stored as a bcrypt hash (`data/password.hash`, readable only by root). Login attempts are limited per client.
- A login takes two things: a session cookie (`HttpOnly`, `SameSite=Lax`, `Secure` when served over HTTPS) and a token that the browser keeps in `localStorage` and sends with every API request. Browsers don't separate cookies by port, so other web apps on the same address receive TheBar's cookie; without the token it only gets them the app logos. The token is only handed out in reply to the password.
- Sessions are listed on the server (`data/sessions.json`, hashes only) and last 30 days from last use. Logging out ends the session there, not just in the browser; changing the password ends all of them.
- Automatic updates are off until you switch them on, and only touch the services you chose ([what they risk](SECURITY.md#automatic-updates)).
- State-changing requests are refused when the browser flags them as cross-site, and need a custom header that other sites can't send (CSRF). A strict Content-Security-Policy allows only TheBar's own scripts.
- First-time setup is limited to direct connections from the local network (see above).
- The container runs as root, because it needs the Docker socket and has to write compose files owned by root. It doesn't expose any other service, and it makes no outbound calls other than to the Docker socket, the logo CDN (jsDelivr) and your registries (for update checks).

Not covered: a single shared password (no users or roles), no two-factor login. If you need those, put TheBar behind a reverse proxy with SSO. Found a vulnerability? Please read [SECURITY.md](SECURITY.md).

## How it works

- `backend/` is a single Go binary with the frontend embedded. It talks to the Docker Engine API over the socket, follows the event stream for instant updates, polls stats every 3 s, and pushes everything to the browser over one server-sent event stream (read with `fetch`, so it can carry the session token).
- `frontend/` is Svelte 5 + Vite. The main bundle is about 47 KB gzipped; the code editor (CodeMirror) and drag & drop load only when needed.
- Logos come from [dashboard-icons](https://github.com/homarr-labs/dashboard-icons) (cached locally), falling back to the app's own favicon, then to a monogram. Card accent colours are picked from the logo.
- The layout (order, groups, nicknames, …) is saved on the server, so every browser sees the same thing.

## Development

TheBar can run against a **fake Docker host** with made-up services: handy for trying the interface without a Docker setup, for hacking on the UI, and for the tests. It never touches the real Docker.

```sh
cd backend && go run ./cmd/fakedocker   # prints the command that starts TheBar against it
```

```sh
# backend on :18800 with auth off
cd frontend && npm ci && npm run build
cd ../backend && THEBAR_AUTH=off THEBAR_DATA=/tmp/thebar THEBAR_LISTEN=127.0.0.1:18800 go run .
# frontend with hot reload (proxies /api and /icons to :18800)
cd frontend && npm run dev
```

## License

[MIT](LICENSE)
