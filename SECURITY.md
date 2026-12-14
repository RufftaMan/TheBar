# Security policy

TheBar controls Docker on the host it runs on, so security reports are welcome and taken seriously.

## Reporting a vulnerability

Please **don't open a public issue** for security problems. Use GitHub's private reporting instead:
**Security → Report a vulnerability** on this repository.

Include what you found, how to reproduce it, and what version or commit you tested. You'll get an answer as soon as I can manage; this is a small hobby project, so please be patient.

## What counts

- Getting access without the password, or reaching someone else's session
- Doing anything beyond loading app logos with only the session cookie (other web apps on the same address receive it)
- Reading or writing files outside TheBar's data folder and the compose files it manages
- Running commands or reaching the Docker API without being logged in
- Cross-site attacks (CSRF, XSS, DNS rebinding) against a logged-in or a not-yet-set-up TheBar
- An automatic update or a before/after command that no logged-in user asked for, for example one caused by an image or a container

## What doesn't

- Everything a logged-in user can do. That is the product: start, stop and edit containers.
- Exposing TheBar to the internet. It's built for a trusted local network; see the Security section of the README.
- A broken or malicious image installed by automatic updates that you switched on. See below.
- Missing features such as multiple users or two-factor login.

## Automatic updates

Off by default. With them on, TheBar pulls and starts new images for the services you chose, without anyone looking at them. Know what that means:

- **Whoever can push to an image's tag can run code on your machine.** That includes a maintainer, someone who took over their account or build pipeline, and the registry. TheBar doesn't verify signatures or scan images.
- **What the new code can do is what the container can do.** For a container with the Docker socket, `privileged`, or wide host mounts, that is the whole host.
- **The waiting time helps, but guarantees nothing.** It leaves time for a bad release to be noticed and withdrawn. It doesn't find one that nobody notices.
- **An update can break an app or convert its data for good.** TheBar doesn't roll back. Keep backups.

To limit the risk: choose automatic updates only for services where you would pull without reading the release notes, use tags that stay within a major version (`image: nginx:1` rather than `latest`), leave databases on **Notify only**, and keep the waiting time.

Before and after commands run as root inside TheBar's container, which has the Docker socket. Anyone logged in can set them; that gives them nothing they couldn't already do by editing a compose file.

## Supported versions

Only the latest commit on `main`.
