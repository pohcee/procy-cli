# procy-cli

The Procy command line: one program, with completion, that targets a [Procy](https://procy.sh/docs/) server. Sometimes it's just better to do things via the CLI.

It works the same with both kinds of server:

- **Hosted (preview):** we run the server for you at [procy.sh](https://procy.sh). Sign up with Google or Microsoft and start with a free trial,
  no payment method needed. See [getting started on procy.sh](https://procy.sh/docs/hosted/getting-started/).
- **Self-hosted:** run the open source [Procy server](https://github.com/pohcee/procy-server) yourself. See the
  [quick start](https://procy.sh/docs/self-hosting/quick-start/).

## Installation

**Linux, macOS and FreeBSD**:

```bash
curl -fsSL https://procy.sh/install-cli | bash
```

**Windows**, in PowerShell:

```powershell
irm https://procy.sh/install-cli.ps1 | iex
```

To update later, run `procy upgrade` (or the installer again). Once a day procy checks for a newer release and says
so on the terminal; `PROCY_NO_UPDATE_CHECK=1` turns that off. A `procy` that came with the Procy client of a device is
updated with the client (`procy service update`).

Then sign in to your server:

```bash
procy login --host procy.sh                 # hosted Procy
procy login --host procy.yourcompany.com    # your own server
```

This installs the newest release for you alone, without an administrator. On Linux, macOS and FreeBSD, every command in
`~/.local/bin` is a link to the program `~/.local/share/procy/bin/procy`, with completion for bash and zsh. The
installer needs `curl` and `tar`. Some commands use programs of the system: `ssh`, `scp`, `rsync`, `sshfs` and, for
[drives](#procy-mount-procy-unmount-procy-mounts) (only on Linux and Windows), FUSE 3. The installer tells which are missing. With
`PROCY_INSTALL_PACKAGES=yes` it installs them with the package manager of Debian, Ubuntu, Fedora, openSUSE, Arch and
their relatives, for which `sudo` may ask for your password.

On Windows, `procy.exe` has the same commands except `rsync` and `sshfs`. The installer also installs the driver for
drives, for which Windows asks for an administrator.

Both short addresses lead to the files `install.sh` and `install.ps1` of the
[newest release](https://github.com/pohcee/procy-cli/releases/latest), in case you want to read them first.

To install from a clone of this repository instead, run `./install.sh` in it. The commands of a clone are links to its
`procy.sh`, which downloads the program of its version the first time. If you installed from a clone before 1.11.0, run
`./install.sh` again after you pull: the commands were links to files that are gone now.

### Completion

The installer sets it up for bash and zsh. For PowerShell, add this line to your profile (`notepad $PROFILE`):

```powershell
procy completion powershell | Out-String | Invoke-Expression
```

`procy completion bash` and `procy completion zsh` print the same for other setups.

### Removing it

Run `procy logout` first to revoke your session, then `~/.local/share/procy/cli/uninstall.sh` (or `./uninstall.sh` in your
clone), which removes the commands and the completion.

## Signing in

### procy login

`procy login` signs this computer in the way the web UI does: it prints a page (only one on
`https://<the server>/`) and a code, you open the page in a
browser (on this computer or any other, e.g. your laptop when this is a server you reached over SSH), check that it
shows the same code and approve. A browser is opened for you when this computer has one; it is never required.

```
$ procy login --host procy.example.com
To sign in, open this page in a browser (on this or any other device):

    https://procy.example.com/cli-login?code=ABCD-EFGH

and check that it shows the code: ABCD-EFGH

Waiting for approval (the code expires in 10 minutes; Ctrl-C to cancel)...
Signed in to procy.example.com as you@example.com in organization Example (org-1).
```

- `--lifetime 30d` sets how long the session lasts (default 30 days; `12h`, `90m` or seconds work too; the server
  may cap it). `--no-browser` (or `PROCY_NO_BROWSER=1`) never opens a browser.
- The session is approved in the organization you are signed in to in the browser. It follows that organization's
  sign-in rules (for example single sign-on only) and is listed with your other sessions in the web UI, where you can
  revoke it.
- `procy logout` revokes the session on the server (and the organization tokens made from it) and deletes it.
- `procy whoami` shows the server, user, organization and credentials in use.

### Organizations

If you belong to several organizations, one session works in all of them:

```
$ procy orgs
  ID     NAME
* org-1  Example
  org-2  Example Labs

$ procy org use "Example Labs"           # the default for later commands (id or name)
$ procy --org org-1 clients              # one command in another organization
$ PROCY_ORG=org-1 procy-ssh client-01    # the same for the procy-* commands
```

For each organization other than the session's own, the CLI gets a token from the server (the server checks your
membership and that organization's sign-in rules) and keeps it with the session until shortly before it expires.

Client names are looked up across organizations: with a session and no `--org` / `PROCY_ORG`, a client that is not in
your default organization is searched for in your other organizations (with short-lived tokens; only that of the
organization used is kept, for 10 minutes). The platform operators' organization is not searched. A client found in
exactly one of them is used, and procy says so on standard error:
`procy: 'client-01' is not in Example (org-1); using the one in Example Labs (org-2).`

- if several organizations have it, the command stops and names them.

### API tokens and profiles (automation)

Scripts, CI and servers that run unattended keep using API tokens. An API token belongs to one organization.

```bash
export PROCY_HOST=procy.yourcompany.com        # the Procy server (API at https://$PROCY_HOST/api/v1)
export PROCY_CREDENTIALS=youruser:yourtoken    # API user and token (or password), sent as HTTP basic auth
# or, for a bearer token:
export PROCY_TOKEN=yourbearertoken
```

Or keep several as named profiles in `~/.config/procy/credentials` (make it `chmod 600`; the CLI warns otherwise):

```ini
[ci]
host = procy.yourcompany.com
credentials = ci-user:ci-api-token

[lab]
host = procy-lab.yourcompany.com
credentials = lab-user:lab-api-token
```

and pick one with `procy --profile ci clients` or `PROCY_PROFILE=ci procy-clients`.

### Which credentials are used

First match wins:

1. `PROCY_CREDENTIALS` (legacy `RPORT_CREDENTIALS`), with `PROCY_HOST`: HTTP basic, exactly as before.
2. `PROCY_TOKEN`, with `PROCY_HOST`: a bearer token.
3. `--profile NAME` / `PROCY_PROFILE`: a profile from `~/.config/procy/credentials`.
4. The session of `procy login`, in `--org` / `PROCY_ORG` if given, else the default organization.

`--org` / `PROCY_ORG` needs a session: with an API token (1-3) it is refused rather than ignored, since the token
can only reach its own organization. `procy --host HOST` overrides `PROCY_HOST` and a profile's host; with a session
it must be the host you signed in to.

### Files

`~/.config/procy/` (or `$XDG_CONFIG_HOME/procy/`, mode 0700):

- `session.json` (0600, changes serialized with a lock on `.session.lock`): the server, user, session token and its expiry, the default organization, the cached
  list of your organizations and the per-organization tokens. Written by `procy login`, `procy org use` and when an
  organization token is made; deleted by `procy logout`.
- `credentials` (yours to write, 0600): the profiles.

Tokens are never printed and never put on a command line, where other users could see them in the process list.

## Renamed from rport-scripts

These commands used to be called `rport-*` (repository `rport-scripts`). The old names keep working:

- `rport-clients`, `rport-ssh`, `rport-scp`, `rport-rsync`, `rport-sshfs`, `rport-tunnel`, `rport-status` and
  `rport-metadata` are still installed, as deprecated names of the matching `procy-*` command with the same
  arguments and the same output. When run in a terminal they print a one-line deprecation notice on stderr; when
  stderr is not a terminal (scripts, CI) they print nothing extra.
- `RPORT_HOST` and `RPORT_CREDENTIALS` are still read when `PROCY_HOST` / `PROCY_CREDENTIALS` are not set.
  `PROCY_*` wins when both are set.
- The `rport-*` names also work with `procy login`, profiles and `PROCY_ORG`.

Please move scripts and profiles to the new names; the old ones will be removed in a future major release.

## Usage

### procy

`procy` is one command for all of the CLI: `procy [--org ORG] [--profile NAME] [--host HOST] <command> [args]`.
Besides `login`, `logout`, `whoami`, `orgs` and `org use`, every `procy-*` command below is a subcommand with the
same arguments and output: `procy clients`, `procy ssh client-01`, `procy rdp client-01`, `procy scp ...`, `procy rsync ...`,
`procy sshfs ...`, `procy tunnel ...`, `procy mount ...`, `procy unmount ...`, `procy mounts`, `procy status`, `procy metadata ...`, `procy credentials ...`.
`procy help [command]` shows the help, `procy version` (or `procy --version`) the version of the CLI.
The `procy-*` commands keep working on their own and use the same credentials (`PROCY_ORG` and `PROCY_PROFILE`
select an organization or profile for them).

`procy service status` shows the Procy client of this device (it only exists after pairing), and `procy service`
starts, stops, restarts, updates and removes it. `procy status --switches` shows what this computer allows: connect
out, accept connections, be managed.

### procy-clients

List all clients connected to the Procy server.

```
$ procy-clients
CLIENT_NAME       CLIENT_ID                                  STATUS   HOSTNAME    TUNNELS
client-01         e0668077-d9b8-40aa-b5e6-420f38b05637       online   10.2.20.10  1
client-02         e0668077-d9b8-40aa-b5e6-420f38b05638       offline  10.2.20.11  0

$ procy-clients --status=online
CLIENT_NAME       CLIENT_ID                                  STATUS   HOSTNAME    TUNNELS
client-01         e0668077-d9b8-40aa-b5e6-420f38b05637       online   10.2.20.10  1

$ procy-clients --status=offline
CLIENT_NAME       CLIENT_ID                                  STATUS   HOSTNAME    TUNNELS
client-02         e0668077-d9b8-40aa-b5e6-420f38b05638       offline  10.2.20.11  0
```

### procy-status

Show the status of the Procy server.

```
$ procy-status
{
  "id": "e0668077-d9b8-40aa-b5e6-420f38b05637",
  "name": "rport-server",
  "version": "0.9.5",
  "fingerprint": "SHA256:fingerprint",
  "clients": 2,
  "tunnels": 1,
  "started_at": "2024-01-24T15:40:47.921937256-06:00",
  "updated_at": "2024-01-24T15:40:47.921937256-06:00",
  "os": "linux",
  "os_arch": "amd64",
  "os_family": "ubuntu",
  "os_kernel": "5.15.0-1023-aws",
  "hostname": "rport-server",
  "cpu_count": 2,
  "total_ram": 4096,
  "free_space": 20480,
  "address": "10.2.20.10",
  "client_id": "e0668077-d9b8-40aa-b5e6-420f38b05637"
}
```

### procy-ssh

SSH into a client connected to the Procy server. You can also optionally execute a command on the remote host.

```
$ procy-ssh client-01
$ procy-ssh client-01 "ls -l /tmp"
```

The username is the one of the client's default SSH credential, or else its `ssh-user` vault entry (older servers have
only the vault entry). `procy-scp`, `procy-rsync`, `procy-sshfs` and `procy-tunnel` use the same one. Only the username
comes from the server: you sign in with the SSH keys on your machine, and saved passwords and keys are not used.

On Linux and macOS, signed in with `procy login` to a server that can sign with them, `procy ssh`, `procy scp` and
`procy rsync` also offer the SSH keys of your Procy account that are allowed for the CLI: before those of your own agent,
through an agent of procy that `ssh` gets as its `IdentityAgent`. The server signs; the private keys never leave it. A key
with a passphrase asks for it on the terminal, once per command. `PROCY_SSH_KEYS=0` turns this off; `procy ssh -v` says
what happens. (Not `procy sshfs`, which stays after procy has ended, and not yet on Windows.)

When a device doesn't accept those keys and asks for a password, `procy ssh` at a terminal offers to add them to the
user's `~/.ssh/authorized_keys` there, as `ssh-copy-id` does: you type the password once more, and then the key signs you
in. It tries the keys alone first (one short connection, once per device), and remembers in `ssh-keys-on-devices.json`
of its config folder a device that accepts them, or that you didn't want them added to. `procy ssh --copy-key client-01`
adds them at any time.

### procy-rdp

Open this computer's own remote desktop program on a client connected to the Procy server.

```
$ procy-rdp client-01
$ procy-rdp -u 'CORP\jo' client-01
$ procy-rdp client-01 3389 192.168.1.50   # another host on the client's network
```

It uses the first one it finds: Remote Desktop Connection (Windows, also from WSL), FreeRDP, Remmina, KRDC,
rdesktop, or the app for `.rdp` files on macOS (Windows App). Without any it says so and opens no tunnel. The username is
the one of the client's default remote desktop credential, unless you give one with `-u`. The program asks for the
password: saved passwords are not used.

### procy-scp

Securely copy files to/from a client connected to the Procy server.

```
$ procy-scp local-file.txt client-01:remote-file.txt
```

### procy-rsync

Synchronize files/directories to/from a client connected to the Procy server using rsync over SSH.

```
$ procy-rsync ./local-dir/ client-01:/remote/dir/
$ procy-rsync client-01:/remote/dir/ ./local-dir/
$ procy-rsync -d ./local-dir/ client-01:/remote/dir/
```

Use `-d` to delete files at the destination that are not present in the source (`rsync --delete`).

### procy-metadata

Show metadata (vault key/value pairs) for a client in JSON format.

```
$ procy-metadata client-01
{
  "ssh-user": "admin",
  "ssh-pass": "secret"
}
```

### procy-credentials

List the credentials saved for a client. It never shows a password or key.

```
$ procy-credentials client-01
TYPE  USERNAME  SECRET       DEFAULT  LABEL
ssh   ubuntu    private key  yes      Admin
ssh   deploy    none         no
rdp   CORP\jo   password     yes      Desktop
```

`SECRET` is what is saved with the username: `password`, `private key` or `none`. `DEFAULT` marks the one used for its
type when none is chosen. `--json` prints the list as the API sends it. This needs a server with credentials; on an
older one, the command says so.

### procy-sshfs

Mount a remote directory from a client connected to the Procy server via SSHFS.

```
$ procy-sshfs client-01:/home/admin /mnt/remote
```

### procy-mount, procy-unmount, procy-mounts

Map a folder of a device, or a share on its network, as a drive of this computer. It works through the Procy server, so
the device needs no open port, and a device with Windows needs no SSH.

This is a beta: keep a backup of important files, and [tell us](https://github.com/pohcee/procy-cli/issues) if something
goes wrong.

```
$ procy mount web-01:/var/www ~/www              # a folder of a device
$ procy mount web-01://nas/projects ~/projects   # a share (SMB) that the device can reach
$ procy mount web-01://localhost/data ~/data     # a share of the device itself
$ procy mount 'web-01:C:\Data' ~/data            # a folder of Windows (for its administrators)
$ procy mounts
$ procy unmount ~/www
```

- `--as 'DOMAIN\user'` signs in with this account. Its password saved in Procy is used if there is one, or you are asked.
- `--read-only` changes nothing on the device.
- `--at-login` maps the drive again at each sign-in to this computer. `procy unmount --forget` ends that.
- Write `--` before a device whose name begins with `-`: `procy mount -- -web:/var/www ~/www`.

What you save is kept on this computer until the device has it, also if the connection breaks or the computer stops.
`procy unmount` waits for that; `--now` doesn't, and then the files are saved when you map the drive again. If the drive
needs you, or can't save for some minutes, a message on the screen says so.

What others make, change or delete on the device shows here within half a minute, or a few minutes in huge folders.

If somebody else changed a file after a program here read it, and that program saves it, nothing is overwritten: what you
saved goes to a copy beside it, such as `plan (conflict, office-pc, 2026-12-16 10.30).txt`, and `procy mounts` lists it.
So do your next saves, until you rename or delete the copy; if a program here has the copy open to change it, they go to
another one. A program that has read the newest version replaces it as
usual. Some things Procy can't know:

- whether a program that has read the newer file, for example to look for changes, then saves what is still an older text;
- which version a file is based on that was made elsewhere and is then copied over the one in the drive, if no program
  here has read an older one;
- which programs have read a file that several had open at the same moment: the system may ask for it only once;
- what was read in the last minute before a power cut;
- on Windows, which program saves if another one has opened the file for it. Then a copy may be made that isn't needed.

Deleting a file deletes it on the device, also if somebody has changed it since you saw it. Which versions were read is
noted, with the names of the files, in the folder of the drive (see below) until `procy unmount --forget`. The contents
of files that are only read are deleted when the drive is unmapped, and at `procy logout`.

A drive keeps unsaved files for each account that it was signed in to the device with, and never saves them as another.

Drives work on Linux (amd64 and arm64) and Windows, with a server that has drives. On Linux they need FUSE 3 (the package
`fuse3`). Files not saved yet, and copies of others, are in
`~/.local/share/procy/drives`, readable only by you. `procy licenses` shows the licenses of what the
program contains.

On Windows, `procy.exe` maps drives to letters, as in `procy mount web-01:/var/www P:`. The installer installs
the driver [WinFsp](https://winfsp.dev) 2.2, for which Windows asks for an administrator. Map drives from a normal prompt:
Windows shows those of an elevated one ("Run as administrator") only to elevated programs, not to Explorer. With
`--at-login`, a console window may appear for a moment at the sign-in.

Drives on Windows use WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos:
<https://github.com/winfsp/winfsp>

### procy mount shared (beta)

Your organization's shared storage as a drive of this computer: one Google Cloud Storage bucket, or Procy storage, that
all sites and people of the organization use. An administrator turns it on and gives user groups read or read and write
access to folders on the website (Settings, Cloud storage, Shared storage).

```
$ procy mount shared ~/shared                   # Linux; on Windows a letter, such as S:
$ procy mount shared S: --read-only
$ procy mount shared S: --cache-size 20GB       # how much of what was only read is kept here (default 10 GiB)
$ procy mount                                   # the drives, and whether shared storage can be mounted
$ procy unmount shared
```

The files go straight between this computer and Google; the server only gives short-lived access to the folders that
your user groups may use. Folders that you may only read are read only on the drive, and folders that you may not see
aren't shown. Access is checked again every few minutes, so a change of the rules, or a session that an administrator
disconnects, takes effect within 15 minutes. What you saved and couldn't be uploaded, for example while shared storage
is over its size limit, stays on this computer and is uploaded later; if an administrator ends the session, the drive is
unmounted and those files are kept until it is mounted again. Linux (64-bit) and Windows only.

### procy operator

For Procy's operators (administrators of the organization `_system`): the features that operators turn on per
organization because they cost them per organization, and the organizations' requests for them.

```
$ procy operator org show ORG
$ procy operator org set ORG procy-storage on --limit 50GB
$ procy operator org set ORG desktop-recordings off
$ procy operator requests
$ procy operator requests --decline ID --answer "TEXT"
```

### procy storage

Copies of a device's folders or shared drives to a Google Cloud Storage bucket, and cloud drives: a bucket that is a
drive on a device, so that its programs use it as a local one. Both are set up on the website (the device's Cloud
storage tab) and run on the device. The files go straight between the device and the bucket, never through Procy.

```
$ procy storage locations          # the buckets of the organization, and how devices reach them
$ procy storage list               # all copies and cloud drives, with their state
$ procy storage list file-server   # those of one device
$ procy storage run COPY           # start a copy now, not at its next check
$ procy storage pause COPY
$ procy storage resume COPY
$ procy storage continue COPY      # let a copy go on that stopped because it would delete many files
```

`COPY` is the id that `procy storage list` shows. `--json` prints what the server answered. With a server that has no
cloud storage, the commands say so.

A cloud drive is like `procy mount`, with the bucket in place of a device: what programs save is kept in a cache on the
device's disk and written to the bucket a few seconds later, also after a break in the connection or a restart; files
that are read are kept in the cache too, up to a size set on the website (10 GiB unless changed; sizes are in MiB and GiB, 1 GiB = 1024 MiB), and the oldest are
dropped first. If a file was changed in the bucket after a program on the device read it, a save doesn't replace it but
goes to a copy beside it, as in drives.

When a drive is moved to another folder or bucket while files still wait to be uploaded, those files go to the old place
first. If the drive moves to another location and the device's access to the old one runs out before they are uploaded,
the drive moves anyway; the files stay in the cache on the device, the website shows how many wait for the old location,
and they are uploaded when the drive is set to that location again. Nothing that wasn't uploaded is deleted.

Not for everything:

- not for databases, disks of virtual machines, mail files such as `.pst`, or other files that several programs or
  computers write at the same time: copy those with the program's own backup;
- renaming a folder renames each file in it, one after another, so for a moment others may see a part of it under each
  name;
- if the bucket has a file and a folder of the same name (which other tools can make), the drive shows the file.

Cloud drives work on Linux (amd64 and arm64, with FUSE 3) and Windows (with WinFsp, as a network drive). On Linux a drive
for all accounts of the device needs the Procy client to run as root, or `user_allow_other` in `/etc/fuse.conf`;
otherwise it is only visible to the Procy client's account, and the website says so. On Windows, the drives of the Procy client's service
are seen by all accounts of the device, and the website says so too. Copies run where the Procy client
runs.

### Direct connections

`ssh`, `scp`, `rsync`, `sshfs`, `rdp`, `forward` and `connect` go through the Procy server, encrypted to the device, or
straight to the device (point to point). It is a choice of your organization, or of a command:

```bash
procy scp --path direct-first backup.tar web-01:/srv/   # straight when the networks allow it, else through the server
procy --path direct forward web-01 8443                 # only straight; exit status 5 if that isn't possible
export PROCY_PATH=direct-first                          # for all commands of this shell
```

No port has to be open on either side: both networks have to let UDP out, and the Procy server introduces the two ends
(WebRTC with STUN; no traffic is relayed). The connection is encrypted between this computer and the device with the same
keys as always, and the server still ends it when your access ends. The device's Procy client must be 0.52.0 or later. The
first line of a command says which way it took. When a direct connection to a device failed, `direct-first` goes through the
server for two minutes without trying again.

`procy mount` isn't among them: the server signs in to the device for it.

`procy direct` is for administrators: how the organization's connections go by default (`procy direct path`), the web
applications that may reach a program on a device, and the devices they reach, with a check of whether a browser can get
through (`procy direct check DEVICE`). All of it is kept in Procy, not in files on the devices. See `procy help direct`.

### procy-tunnel

Create a tunnel to a client connected to the Procy server. The optional second argument sets the remote port (default: `22`).

```
$ procy-tunnel client-01 3389
```

Pass a third argument to instead forward through the client to another host reachable on its network (e.g. a device on its LAN), rather than to the client itself:

```
$ procy-tunnel client-01 104 192.168.1.50
```

## When the network fails for a moment

The commands get over a short network failure or server error (such as HTTP 503) by themselves, and say so on stderr:

```
$ procy clients
procy: no answer from procy.example.com (curl error 7); trying again (2 of 4)...
```

- Requests that only read are tried up to four times, with short pauses; after 20 seconds no new try starts. Then the
  command fails with the last error. An answer that stops for 12 seconds counts as a failure.
- Requests that change something are sent once. The exception is a new tunnel: without a clear answer, procy looks
  whether the server has created it, and asks once more only if not.
- `procy login` keeps waiting for your approval until the code expires.
- A refused sign-in or a block (HTTP 401, 403, 423, 429), an unknown client and a certificate that isn't trusted are
  never tried again.
- If one of your organizations can't be searched for a client, the command names it instead of saying that the client
  doesn't exist.

## When the server or a device is away for a moment

The Procy server restarts for an update, and devices reconnect now and then. The commands that connect to a device
(`procy ssh`, `scp`, `rsync`, `sshfs`, `rdp`, `forward`, `connect --stdio`) wait for it while they connect, and say
so in one line on stderr:

```
$ procy ssh web-01
The Procy server is stopping. Trying again for up to 60 s (Ctrl+C to stop).
```

- They wait up to 60 seconds, with pauses of 1 to 8 seconds that differ from one computer to the next. Only connecting
  is tried again: nothing is sent twice.
- A device that has been offline for longer than two minutes isn't waited for. When the server doesn't say since when
  it is offline, the wait is 10 seconds.
- Refusals are never tried again: your sign-in, your access, the rules of your organization, the device's settings,
  a device that can't be reached encrypted to itself with `PROCY_END_TO_END=1`. Waiting never opens a tunnel instead,
  and never lowers end to end.
- `PROCY_CONNECT_WAIT=SECONDS` sets the wait; `PROCY_CONNECT_WAIT=0` turns it off, and the repeats below too.
  `procy connect` and `procy forward` also take `--wait SECONDS`. `procy connect --check` answers at once unless one of
  these is given.

### Connections that go on after a break

A connection encrypted from this computer to the device (`procy ssh`, `scp`, `rsync`, `rdp`, `forward`,
`connect --stdio`) goes on after a short break of its way: a restart or update of the Procy server, the load balancer
cutting long connections, the device's or this computer's network, this computer sleeping for a moment. The device
keeps its connection to the service (sshd, Remote Desktop, a database) open while procy connects again by itself,
through any server, and both ends send what the other missed. The program sees a stall, never a gap or a repeat: the
shell stays the same, a copy goes on where it was.

```
$ procy ssh web-01
...
Connection to web-01 paused (server restarting); continuing…
Connection to web-01 continued after 7 s.
```

- Nothing is said for a pause under 3 seconds; `--quiet` says nothing about pauses.
- It needs a Procy server and a device's Procy client that can do it; with older ones, connections work as before.
  `PROCY_RESUME=0` turns it off. `PROCY_CONNECT_WAIT` doesn't change it: that is the waiting while connecting, and the
  repeats below.
- The device holds a paused connection for 90 seconds (its `[connections] resume_hold`); procy tries for that long and
  15 seconds more, a few tries a second at first and then every 2 seconds, spread out across computers.
- Every new try is checked as a new connection: your sign-in, your access, the device not paused. A refusal ends the
  connection at once, as does the server's end (a sign-out, lost access, the transfer limit). The device must prove the
  same key as before, and only you (this computer's key, with a secret the server never sees) can continue it. A try
  that meets another key sends nothing and counts as failed: the next tries go on, and if none works in time, procy
  says that the key didn't match.
- Ctrl+C, or the end of the program, ends a paused connection at once: procy tries for up to 3 seconds to tell the
  device to close its side; else the device closes it when its hold time ends.
- It can't survive a restart of the device's Procy client or of procy itself; then the connection is lost, as below.

When a connection is lost after it was open (it couldn't go on, or it isn't one that can):

- `procy ssh` without a command, at a terminal, connects again and opens a new shell, and says that it is a new one.
  It does so three times in a row at most (a session that lasted a minute starts the count again). Ctrl+C stops it.
- `procy ssh` with a command never runs it twice. It says that the connection was lost and that the command may or may
  not have finished, and ends with a status that isn't 0.
- `procy scp` and `procy rsync` copy again from the start, three times at most. Not when a side is standard input or
  output, a pipe, or a special file such as `/dev/...`.
- `procy forward` and `procy rdp` keep listening. The connection that was open ends; new ones wait for the server
  or the device (at most 32 at once), and a waiting one ends at once when its program closes it. The forward only stops
  for Ctrl+C, a sign-out, the loss of your access, or a refusal by the device or its settings.
- `procy sshfs` reconnects by itself (`-o reconnect`), and each new connection waits as above.

## Tests

```bash
npm test        # or: bash test/run.sh
```

The program is in [drive/](drive); the tests need Go, `bash` and `jq`.

- `test/run.sh` runs every command against a stubbed `curl`, `ssh`, `sleep` and friends, so it needs no server. It builds
  the program with the tag `procytest`, which makes it use those stubs; a release never has it.
- `PROCY_TEST_BASH=1 bash test/run.sh` runs the same tests with the Bash commands of before, which are in
  [test/bash](test/bash) to compare with. With `python3` and `openssl`, some also run the real `curl` against a local server
  that drops connections and cuts answers short (`test/flaky-server.py`).
- `cd drive && go test ./...` runs the program's own tests. Those that map real drives need FUSE 3 or WinFsp.

The drive tests run against Procy's fake server; `PROCY_TEST_BACKEND=gcs` runs them against a fake Google Cloud Storage
bucket instead (`TestOnGCS` does that from a normal run), and `PROCY_TEST_TRACE=1` logs each request. `PROCY_TEST_MOUNT=1`
maps a real cloud drive in `internal/clouddrive`, which needs FUSE 3.

Some save files in random orders: `PROCY_TEST_SEEDS=5000 go test -run TestRandom ./internal/vfs` tries more of them, and
`PROCY_TEST_SEED=12` only the one that failed.

## Contributing

Pull requests are welcome. Please open an issue first to discuss what you would like to change.

## License

Apache-2.0. `drive/internal/rclone` has parts of [rclone](https://rclone.org), under the MIT license. What else the
programs for drives contain is in [third-party.txt](drive/internal/licenses/third-party.txt).
