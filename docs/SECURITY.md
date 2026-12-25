# Wargo security model

Wargo gives whoever signs in a terminal, the Docker socket and access to the
server's files. In practice that is root access, so treat Wargo like SSH: use
strong sign-in methods, keep it up to date, and ideally put an extra login
layer such as Cloudflare Access in front of it. This page explains what
protects you and what you should set up yourself.

## How to report a vulnerability

Please report vulnerabilities privately through a
[GitHub security advisory](https://github.com/kushalpandya/wargo/security/advisories/new),
not in public issues.

## At a glance

- Wargo runs as your admin account, never as a permanent root process (except
  in [container mode](#container-mode)).
- A native install listens only on `127.0.0.1:2207`. You publish it through
  an HTTPS proxy or tunnel.
- Requests must use a hostname Wargo knows, which blocks DNS rebinding
  attacks from malicious web pages.
- Exactly one admin account can sign in, with a passkey or with its password
  plus a second factor.
- Wrong passwords are slowed down by Wargo itself, without locking your
  account out of SSH or sudo.
- Every admin action asks for approval each time: your sudo password or a
  passkey.
- The file manager stays inside the folders you allow.
- Integration secrets are encrypted at rest and never sent to the browser.
- AI agents and Warden are off by default, and anything risky they ask for
  waits for your approval.
- Every change, sign-in and approval is written to the audit log.

## How Wargo runs

This section describes the native install. The Docker image works
differently, see [Container mode](#container-mode).

- **As your admin account.** Wargo runs as the admin account that signs in,
  not as root and not as a separate service user. That way the system can
  check your password, and files you create in the terminal or file manager
  belong to you.
- **On loopback only.** It listens on `127.0.0.1:2207` by default, so only
  the server itself can reach it. Put nginx, Caddy or cloudflared in front to
  use it from elsewhere (see
  [INSTALL.md](INSTALL.md#access-from-anywhere)).
- **Known hostnames only.** Every request must use an IP address,
  `localhost`, a private name (such as `.local`, `.lan` or `.home.arpa`), the
  server's own hostname, or a name listed in `auth.origins`. Anything else is
  refused, so a web page that points its own domain at your server can't
  talk to Wargo.
- **Proxies.** Forwarded client addresses are trusted only from the proxies
  listed in `auth.trusted_proxies`.
- **Strict browser headers.** Every response carries a content security
  policy without inline scripts, refuses to be framed, and turns on HSTS over
  HTTPS.
- **Few outside requests.** Wargo contacts the internet only for things you
  can see or switch off: your public IP, the weather on Home, app icons,
  container and OS update checks, and the integrations and app health checks
  you set up. Update checks and the weather can be turned off in Settings.
- **Installable app.** The browser keeps a copy of Wargo's own app files so
  the installed app opens quickly. It never stores your data: everything
  private always comes from the server, so signing out leaves nothing behind
  on the device.
- **Push notifications** are encrypted for your device, so the push service
  that delivers them can't read them. They contain only a short title and
  text (which can include names such as a container or torrent). A device
  stops receiving them as soon as the session that registered it ends.

## Signing in

Exactly one account can sign in (`auth.user`), and it must be in an admin
group (`wheel`, `sudo` or `admin`, detected automatically). There are three
ways in:

1. **A passkey.** It counts as two factors on its own. Passkeys are tied to
   the hostname you register them on and need HTTPS (or `localhost`), so list
   every public address in `auth.origins`.
2. **Your server password plus a two-factor code (TOTP).** Setting up a code
   is required on first sign-in while `auth.require_totp = true` (the
   default). Each code works only once.
3. **Your server password plus a recovery code.** You get ten single-use
   codes.

Once you have a second factor, a password alone never signs you in.

**Rate limiting.** Wargo checks passwords with its own minimal system login
rule, which deliberately leaves out the usual "lock the account after three
failures" behaviour. Otherwise anyone on the internet could lock you out of
SSH and sudo. Instead, Wargo slows attackers down itself:

- After three wrong passwords from one address, each further attempt waits
  longer, up to 15 minutes.
- At most 30 failures per minute are allowed across all visitors. Addresses
  that signed in successfully in the last 30 days, and passkey sign-ins, are
  exempt, so an attacker can't lock you out.
- Every failed attempt gets the same error and takes at least 3 seconds, so
  the response doesn't reveal whether the username was right.

**Sessions.** A session ends after 30 minutes of inactivity
(`auth.session_idle`) or 12 hours in total (`auth.session_max`). Tick **Keep
me signed in** to stay signed in for up to 30 days unused
(`auth.session_remember`) and 90 days in total
(`auth.session_remember_max`). This works only over HTTPS or on `localhost`,
and admin actions still ask for approval every time. Signing in again from
the same browser replaces its earlier session. You can review and end
sessions in Settings > Security.

**Locked out?** Run `wargo admin reset-auth` on the server. It removes
passkeys, two-factor codes, recovery codes and sessions, so you can sign in
with your password and set them up again.

## Admin actions without permanent root

Wargo never keeps root access. Actions that need it (stopping another user's
process, editing files owned by root, installing updates, compose updates,
restarting the server) ask for approval every time, in one of two ways:

- **Your sudo password (default).** The browser asks for it, sends it with
  that one request, and Wargo passes it to sudo and forgets it. It is never
  written to disk or to logs, and sudo never reuses an earlier approval.
- **A passkey, through the privileged helper (optional).** `wargo-privd` is a
  small root service you can install. It keeps its own list of trusted
  passkeys, asks for a passkey confirmation tied to the exact action, checks
  it itself, and then runs only commands from a fixed list. Even a
  compromised Wargo web process can't get root without your authenticator.

The work itself is done by a small part of Wargo that offers only a fixed set
of strictly checked operations. It never runs a shell and refuses symbolic
links in file paths. The root terminal (`sudo -i`) asks for your password
inside the terminal; Wargo never sees it.

## Files

The file manager only works inside the folders listed in `files.roots`.
Paths with `..`, absolute paths and symbolic links can't escape them, and
normal Linux permissions for your account still apply. Previews of uploaded
content are sandboxed, and HTML and SVG files are never run. Archive
extraction has size and file-count limits.

## Container mode

When Wargo runs from the Docker image ([DOCKER.md](DOCKER.md)), the model is
different:

- **Wargo is root** inside a privileged container that shares the host's
  processes, network and filesystem. Nothing separates Wargo from the host:
  if Wargo is compromised, the host is compromised as root. "No permanent
  root" does not apply. Sign-in, sessions, cross-site protection, headers,
  approvals and the audit log work as on a native install.
- **Startup check.** Wargo refuses to start unless it really is in that
  setup (root, host filesystem mounted, host process list shared).
- **Signing in.** The password is checked against the host's own account
  database. Only an admin group member can sign in, never `root`. By default
  that is the first regular member of `wheel`, `sudo` or `admin`, and Wargo
  logs which account it picked at startup.
- **Acting as you.** File actions, update checks, `docker compose` and
  terminals run with your account's permissions on the host, so they behave
  like a native install.
- **Approvals.** Every admin action still needs your account's password or a
  passkey, each time. `wargo-privd` is not used, because its promise can't
  hold when Wargo already is root.
- **Protecting itself.** Wargo asks before stopping or restarting its own
  container. To update itself, it starts a short-lived helper container with
  no network and no extra privileges that only recreates Wargo's container.
- **Network.** The image listens on `0.0.0.0:2207`, so it is reachable on
  your local network right away. Over plain HTTP your password and session
  can be seen by others on that network. Put HTTPS in front, or set
  `WARGO_LISTEN=127.0.0.1:2207` to keep it on the server only.

## Integrations

- **Encrypted secrets.** API keys, passwords and tokens for Prowlarr,
  Transmission, Plex and Jellyfin are encrypted with a key unique to your
  install. They are never sent to the browser or written to the audit log.
- **Secrets stay with their server.** A saved secret is only ever sent to the
  address it was saved for. To test or save a different address, you enter
  the secret again.
- **Import.** Wargo can read a key from a container's config folder (such as
  Prowlarr's or Plex's), but only for containers it detected itself, with
  your permissions, and without following symbolic links.
- **Jellyfin.** Wargo never reads Jellyfin's files. You paste its API key,
  and Wargo sends it only in a request header to the address you configured.
- **Posters and downloads.** Wargo fetches Plex and Jellyfin posters and
  Prowlarr download links itself, so the browser never needs those secrets.

## macOS

- Wargo runs as a LaunchAgent in your login session, so it only runs while
  you are logged in.
- Passwords are checked by macOS. Touch ID and smart cards are left out of
  Wargo's sign-in on purpose.
- To reach Desktop, Documents, Downloads, iCloud Drive or external drives,
  give `/usr/local/bin/wargo` Full Disk Access. You have to grant it again
  after every upgrade or rebuild.
- If Touch ID is enabled for sudo, an approval from another device waits for
  the Touch ID prompt on the Mac to time out before your password is used.
- Not available on macOS: OS updates, System Events, sensors and
  `wargo-privd`.

## Warden

Warden looks after your server when you are not watching: it restarts
containers that stop working, cleans up disk space, reconnects the network
after an outage, points out security settings worth fixing and tells you
about problems it can't fix. It replaces tools like autoheal and does more.

Warden is **off by default**. On its own it only does what Wargo's user can
already do; anything that needs admin rights waits for your approval like
any other admin action, with your password or a passkey. Volumes and Wargo's
own container are never touched. Everything Warden does is written to the
audit log, marked as Warden's, so you can always see what happened and why.

### Turn it on

Open **Settings > Maintenance** and switch on **Warden**. Each area then has
its own switch, so you can leave out anything you'd rather do yourself:

- **Containers**
- **Processes**
- **Disk cleanup**
- **Network**
- **Security**

Only the areas your server has are shown (no Containers without Docker, for
example).

To leave one container alone, open it on the Containers page and turn off
its **Warden** switch. Containers labelled `autoheal=false` are left alone
too, so labels you set for autoheal keep working.

### What Warden does on its own, and what it asks first

Warden acts on its own only when the fix needs no admin rights and can be
undone by running things again (a restart, removing a cached copy).
Anything that needs admin rights, or that could stop work you started on
purpose, waits for your approval.

| Area | On its own | Asks you first | Only tells you |
| --- | --- | --- | --- |
| Containers | Restart a container whose health check fails or whose web page stops answering, then the containers sharing its network | | |
| Processes | Restart a container piling up zombie processes; remind a host program to collect its own | Stop a process that keeps a core busy or uses half the memory for a long time | Processes stuck waiting on a disk; zombies a host program keeps leaving |
| Disk cleanup | Remove Docker images no container uses, build caches, leftovers of Wargo's updates, AUR build files, old Homebrew versions | Clear the package manager's cache (pacman, apt, dnf, zypper, apk) | Unused Docker volumes; containers whose logs have no size limit |
| Network | Reconnect, then restart the network service (after you allow it once) | | Outages; a VPN container sending traffic through your home address |
| Security | | | No firewall; SSH settings; bursts of failed SSH logins; container ports open past the firewall; containers that can take over the server; known vulnerabilities in container images |

Warden tries each fix a few times, waiting longer between tries. If a fix
keeps failing it gives up and tells you, rather than restarting something
over and over. That notice closes by itself once the problem stops
coming back. If you deny a request, Warden doesn't ask for the same thing
again for a week (a day if you leave it unanswered).

### Containers

When a container's health check fails, or its web page stops answering,
Warden restarts it. Containers that share its network (for example a
download client running through a VPN container with
`network_mode: container:gluetun`) lose their network when it restarts, so
Warden restarts them once it is healthy again. It does the same when you
restart the container yourself, and for compose dependencies marked
`restart: true`.

Wargo's own container, containers being updated and paused containers are
never touched. The `autoheal.stop.timeout` label sets how long Docker waits
before stopping a container, as with autoheal.

### Processes

- **Zombie processes** can't be stopped; the program that started them has
  to collect them. When a container piles them up, Warden restarts it and
  suggests adding `init: true` to its compose file, which prevents it.
- **Busy processes**: transcodes and backups use a whole core for hours on
  purpose, so Warden never stops a process by itself. It asks you, and the
  request expires after two hours.
- **Stuck processes** waiting on a disk or network share can't be stopped by
  anyone. Warden tells you, since the disk or share is usually the problem.

### Disk cleanup

Cleanup runs weekly, and soon after a disk passes 90% full. Nothing is
removed in the first week after you turn on Warden's disk area, even if a
disk is full, so turning Warden on never clears space right away.

- **Docker images**: for each image, Warden keeps the versions your
  containers use (running or stopped), one older version to roll back to,
  and anything newer you pulled but haven't deployed. Images no container
  uses are removed. Images you built or loaded yourself are kept while
  they have a name, since there may be no copy to pull again.
- **Package caches**: pacman keeps the installed version of each package and
  one older one, and drops packages you uninstalled. Other package managers
  clear their download cache. This needs admin rights, so Warden asks, and
  only when it frees at least 200 MB.
- **AUR build files** (pamac, yay, paru) and **Homebrew** (`brew cleanup`)
  are cleared as your user, never during a build or an upgrade.
- **Volumes are never removed**: one may hold a stopped project's data.
  Warden lists the unused ones so you can decide.
- Containers that keep logs without a size limit are listed with the
  setting that fixes it.

### Network

Warden checks the connection every minute, step by step: the link, the
router, the internet, then name lookups (DNS). When it fails, the outage
records where it broke and how long it lasted.

During an outage your approval can't reach the server, so network fixes are
the one exception to asking each time: they need a one-time permission. On
Linux, switch on **Allow Warden to fix the network** in the Warden card and
approve it once. This installs a polkit rule that lets Wargo's user
reconnect network devices and restart NetworkManager, systemd-networkd or
systemd-resolved, and nothing else. In container mode the same switch allows
Wargo to run exactly those commands on the host. Turn the switch off to
remove the rule. On a Mac no permission is needed: Warden turns the
connection that went down (Ethernet, Wi-Fi or an adapter) off and on, as
you could in System Settings › Network. It comes back on by itself even if
Wargo stops halfway. This works when Wargo runs as an administrator
account, the usual setup, unless "Require an administrator password to
access system-wide settings" is on in System Settings › Privacy & Security
› Advanced.

If you run Gluetun, Warden also checks every 10 minutes that its traffic
leaves through the VPN, and tells you if it uses your home address instead.

### Security

Warden checks every half hour how open your server is, and only reports
what it finds: changing a firewall or blocking addresses could lock you out,
and then no approval could reach the server to undo it.

- **Firewall**: whether ufw, firewalld, nftables or iptables is on (on a
  Mac, the firewall in System Settings). None on is common behind a home
  router, so this is low on the list; the suggested fix allows SSH before
  turning a firewall on.
- **Ports open past the firewall**: Docker writes its own firewall rules
  ahead of ufw's and firewalld's, so a port a container publishes on every
  address is open whatever the firewall says. Warden lists them with how to
  publish them on `127.0.0.1` or your LAN address instead.
- **SSH**, while an SSH server runs: signing in as root with a password,
  or password sign-in for everyone. Warden reads the settings the way the
  SSH server does, including files in `sshd_config.d`.
- **Failed SSH logins**: twenty or more in an hour. Warden suggests turning
  off passwords and installing fail2ban or CrowdSec, or reaching SSH over a
  VPN; it never blocks anyone itself. The finding clears after a quiet day.
- **Containers that can take over the server**: privileged containers, and
  those with the Docker socket, the host's processes or the `SYS_ADMIN`
  capability. Each is as good as root on the host. Containers on the host's
  network are noted too.

#### Known vulnerabilities

In the Security area you can also pick a scanner for known vulnerabilities
in your containers' images. It is **off by default**, because both send
something outside your server:

- **OSV.dev** reads the list of installed packages in Debian, Ubuntu and
  Alpine images (nothing runs in your containers) and sends the package
  names and versions to [OSV.dev](https://osv.dev), Google's open
  vulnerability database. Other images are skipped.
- **Trivy** runs the Trivy scanner (`aquasec/trivy`) in a container of its
  own. It downloads its vulnerability database and each image from its
  registry, and scans everything in it, including the libraries an app
  bundles. It gets no access to Docker or your files, only a cache volume
  of a few GB, which Warden removes when you pick another scanner. Images
  you built yourself have no registry copy and are skipped.

Each image is scanned once a day, and as soon as a new version runs. Warden
reports only vulnerabilities with a fix released, since those are what
updating removes, and says whether an update to the image is waiting. When
none is, the image's maintainer hasn't rebuilt it yet.

### Wargo itself

When Wargo runs as a systemd service, systemd restarts it if it stops
answering for two minutes. On a Mac, while Warden is on, Wargo restarts
itself after three minutes without answering. In Docker, the container's
health check reports it.

### Approvals

Fixes that need your approval appear in the bell (category **Warden
approvals**), by push if you turned it on, and in the **Waiting for
approval** list in Settings > General. The approval page shows what Warden
found, exactly what it will run, and how much space it frees. If Wargo
would normally ask for your password or a passkey, the page asks too.

Requests expire after 12 hours (two for busy processes). Warden keeps at
most 10 waiting at once, and shares the limit of 50 with AI agents. If Wargo
restarts (an update does) before you answer, the request is closed and
Warden asks again.

### See what Warden did

**Home** shows a Warden section in its Activity card: what Warden found and
left to you, most severe first (open one to see what it means and what to
do), then what it did in the last week. A finding stays until the check
that raised it no longer finds it.

Everything is in **System Monitor > Audit**: choose **Warden** in the source
filter (**Open audit log** in the Warden card opens it that way). Each entry
says what Warden found, what it ran, the result, and how much space a
cleanup freed.

Notifications come in three categories you can set in **Settings >
General > Notifications**:

- **Warden fixes**: in the app only, by default.
- **Warden problems**: something Warden can't fix, or stopped trying to.
  Low findings stay on Home without a notification, and security findings
  notify only when they are high or critical.
- **Warden approvals**: a fix waiting for you.

### Moving from autoheal

Turn on Warden with the Containers area, then stop and remove the autoheal
container. Your `autoheal=false` and `autoheal.stop.timeout` labels keep
working. Unlike autoheal, Warden also restarts containers sharing a
restarted container's network, waits for a container to be healthy before
that, and gives up instead of restarting a broken container forever.

## AI agents (MCP)

AI agents can use a small set of Wargo tools over MCP. It is **off by
default**. An agent can look at the server, do a few everyday things, and ask
for admin actions that only you can approve. Its token works only for agent
tools, never for the web app. Agents get no terminal, no files, no power
actions and no access to Wargo's own settings. By default only clients on
your local network can connect. See [MCP.md](MCP.md) for details.

## Audit log

Sign-ins and sign-outs, account changes, every approved admin action and every
change Wargo makes (process signals, container actions, file changes,
terminal sessions, torrent actions, settings, upgrades) are logged with the
time, address, browser, result and approval method. Agent actions are marked
with the agent's name, and Warden's as Warden's. Open it in System Monitor, Audit.

Known patterns of passwords, tokens and API keys are replaced with
`[redacted]` before anything is stored. Entries are kept for 180 days (at
most 50,000).

## Post-quantum cryptography

The connection that matters most is HTTPS between your browser and your
proxy. With a current proxy it already uses post-quantum key exchange, so a
recording of your traffic can't be decrypted later by a quantum computer (see
[INSTALL.md](INSTALL.md#access-from-anywhere)). In Wargo itself:

- Its own outgoing HTTPS requests use the hybrid post-quantum key exchange
  (`X25519MLKEM768`) whenever the other side supports it.
- Saved secrets use AES-256 encryption and tokens are stored as SHA-256
  hashes. These stay strong against quantum computers.
- Passkeys and push notifications use classical cryptography, as their
  standards require. Signatures are only at risk once a quantum computer
  exists, not from recordings made today. A recorded push could be decrypted
  later, but it holds only a title and a short line, never a secret.
  Post-quantum passkeys are not offered yet, because few authenticators
  support them.

## Known limitations

- `wargo-privd` asks for a passkey for each action, but a compromised web
  process controls what you see, so it could turn one approval into another
  operation from the helper's fixed list.
- In container mode nothing separates Wargo from the host.
- Correct rate limiting and audit addresses behind a proxy depend on the
  proxy sending `X-Forwarded-For` and on `auth.trusted_proxies`.
- Loopback is a trusted proxy by default, so another account on the same
  server could make its sign-in attempts look like they come from elsewhere.
  Remove loopback from `auth.trusted_proxies` if nothing on the server
  proxies Wargo.
- PDF previews are not sandboxed, because browsers' PDF viewers refuse to run
  in a sandbox.

## Recommendations

1. Put HTTPS in front of Wargo, and ideally Cloudflare Access or another
   login proxy.
2. Register a passkey, and keep your recovery codes somewhere offline.
3. Keep Wargo up to date.
4. Set `auth.trusted_proxies` to match your proxy setup.
5. Keep Transmission's download directory for downloads only if you let
   agents manage torrents.
6. Never turn on `dev.auth_bypass` on a server you expose. Wargo ignores it
   unless it listens only on `127.0.0.1`.
