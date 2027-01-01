# Install a gateway

This page shows four ways to start a gateway instance: a script for a Linux machine, the Linux packages by hand, Docker and Helm. Each way enrolls the instance with a join token and keeps its identity on disk. Pools, instances and certificates: [gateway.md](gateway.md).

The easy path is the Gateways page. Click **Add gateway**, name the pool and click **Create pool**. The page makes a token and prints the command of the tab you pick (**Linux**, **Docker** or **Kubernetes**). It shows `Gateway connected` when the instance has joined. The commands below are the ones the tabs print.

The machine needs outbound HTTPS to the server address in the command and outbound TCP to the tunnel port `8443` ([gateway.md](gateway.md#firewall)). The Linux way also needs outbound HTTPS to `pkg.werbot.com` and to the mirrors of your distribution. With the [relay](gateway.md#relay) on it needs no inbound port. A gateway in Docker or Kubernetes accepts only an `https://` server address, and a pool created before 1.3 is reached only after you turn its relay on.

## Install

```sh
curl -fsSL https://werbot.example.com/install.sh | sudo sh -s -- --token wjt_...
```

Every Werbot server serves `/install.sh` with its own address (`WERBOT_WEB_URL`), its version and the public key of the package repository filled in. Read it first if you like: `curl -fsSL https://werbot.example.com/install.sh | less`.

The machine needs systemd, root, and Debian or Ubuntu (`apt`) or Rocky, RHEL, CentOS or Fedora (`dnf`), on `amd64` or `arm64`. The script is tested on Debian 13, Ubuntu 24.04 and Rocky 9. The server address must be `https://`; `http://` is accepted only for a loopback host, and for any other `http://` address the Linux tab shows no command. Any other system stops at `unsupported distribution`: use [Docker](#docker).

The script checks everything it can before it changes anything. Then it:

1. adds the signed package repository (`https://pkg.werbot.com`) with the public key it carries: `/etc/apt/keyrings/werbot.asc` and `/etc/apt/sources.list.d/werbot.list`, or `/etc/pki/rpm-gpg/RPM-GPG-KEY-werbot` and `/etc/yum.repos.d/werbot.repo` with `gpgcheck=1` and `repo_gpgcheck=1`;
2. installs the package `werbot` ([Packages](#packages)) of the server's version. An Enterprise server gets the newest Community package of its minor release, a development build or pre-release the newest package;
3. writes `/etc/werbot/gateway.env` (mode `0600`) with the server address, the data directory and the token;
4. enables and restarts `werbot-gateway.service` and waits up to 60 s for the line `tunnel: connected` in its journal;
5. removes the token from `gateway.env`.

Exit code `0` means the gateway has a live tunnel to the server. `1` means refused or failed, and the last line says why. `2` means a wrong argument, and the usage is printed. A failed installation puts back the repository files of an earlier run.

| Option | Meaning |
| --- | --- |
| `--token <token>` | Join token of the pool (`wjt_…`). |
| `--token-file <path>` | Read the token from a file instead. Use one of the two. |
| `--with-host <token>` | Also add this machine as an SSH host with this host token (`wht_…`): [below](#with-host). |
| `--host-login <login>`, `--host-name <name>` | Login and resource name of that host (default: the user who runs `sudo`, or `root`; the short host name). They need `--with-host`. The login has no single quote. The name matches `^[a-z0-9-]{1,63}$`. |
| `--ssh-addr <addr>` | SSH listen address of the gateway (default `:2222`), for example `:2022` when the port is taken. |
| `--repo <url>` | Package repository, `https://` or `file://` (default `https://pkg.werbot.com`). A mirror needs only this. |
| `--repo-key <path>` | Public key file (ASCII armor) of a repository that Werbot did not sign. |
| `--version <x.y.z>` | Gateway version (default: the version of the server). |

Write each option as `--option value`. The script has no environment variable.

### Where the token can be seen

The token is in the arguments of the command. While the command runs, every local user sees it in `ps`. It stays in your shell history and in the log of `sudo` (`/var/log/auth.log`, the journal, `auditd`). The script passes the token to no other command and prints it nowhere. It stays in `gateway.env` until the gateway is up, and in the environment of the running process (readable by root and the user `werbot`) until its next restart.

The token from the Add gateway page works once and for one hour, so a copy in these places is useless after the install. On a machine that is enrolled already the token is not spent: it stays valid until it expires, so revoke it on the pool page after the run. A token you made by hand on the pool page can live longer: make it short and single use too. `--token-file` keeps the token out of the arguments:

```sh
sudo sh -c 'umask 077; cat > /root/werbot-token'   # paste the token, press Ctrl-D
curl -fsSL https://werbot.example.com/install.sh | sudo sh -s -- --token-file /root/werbot-token
sudo rm /root/werbot-token
```

A host token for `--with-host` has no file form and is visible in the same places. It works once and for one hour too.

### Running it again

The script is safe to run again. Every run needs a token (`--token` or `--token-file`); without one it prints the usage and exits with `2`. Add `--version` for another version than the server's. Every run restarts the gateway, so the sessions open on it end after the drain time of 30 s ([gateway.md](gateway.md#readiness-shutdown-and-limits)). A machine that is enrolled keeps its identity: the script says `this gateway was enrolled already` and does not use the new token. The gateway stays in its pool. The script of another server is refused before any change (`this gateway belongs to another Werbot server`). To move the machine to another server or pool, remove `/var/lib/werbot/gateway/gateway.json` and run it again.

The script never lowers the version silently: when a newer `werbot` is installed than the server, it stops and tells you to pass `--version`.

### When it stops

- `the gateway is enrolled but has no connection to the server`: the machine does not reach the tunnel port of the server (TCP, `8443` by default). The service keeps trying and needs no new token; it goes online by itself when the server is reachable.
- `the service runs, but its journal does not show the connection`: the machine has no journald storage, or `WERBOT_LOG_LEVEL` is above `info`, so the script cannot see the line it waits for. The gateway can be online: look at the Gateways page. You need no new token.
- `its SSH port is taken`: add `--ssh-addr :2022`.
- `this gateway belongs to another Werbot server (<tunnel URL>)`: the machine has an identity of another server, and the script stops before any change. Remove `/var/lib/werbot/gateway/gateway.json` and run it again to move the machine here.
- `the gateway starts again with the settings it had before`: an enrolled gateway did not start with the settings of this run (a taken port, a broken package). The script puts the earlier `gateway.env` back and restarts the gateway; check the Gateways page. An option of the failed run, such as `--ssh-addr`, is not kept. When the run changed the package, the line `the package has changed: --version <earlier version> goes back` comes first: run the script with that version to go back.
- `the join token is no longer in /etc/werbot/gateway.env`: the gateway has no identity and did not start; `journalctl -u werbot-gateway` says why. The earlier `gateway.env` is back, and it is empty on a machine that had none. Make a new token and run the command again.
- `<file> replaces the unit of the package`: a unit file of yours outside `/usr/lib/systemd` and `/lib/systemd` (also in `/etc/systemd/system`, `/usr/local/lib/systemd/system` or `/run/systemd/system`, a masked unit included) would override the packaged one. Move it away and use a drop-in `werbot-gateway.service.d/*.conf` for your settings.
- `cannot enable werbot-gateway.service`: systemd refused to enable the unit; its message is above this line.
- `werbot <version> is installed and newer than this server`: name the version you want with `--version`.
- `interrupted`: you pressed Ctrl-C or the shell closed during the install. Run the command again. If the script was interrupted while the package manager worked, the package can be installed without its repository, or half installed. If `dpkg` reports an interrupted run, run `sudo dpkg --configure -a` first. A run that fails or is interrupted on a gateway that does not serve puts the earlier `gateway.env` back; an enrolled gateway is restarted, one without an identity is disabled.

## Packages

The script installs the package `werbot` from the repository at `https://pkg.werbot.com`. You can do the same by hand, with the version of your server in place of `1.3.1`. Each rpm and the repository metadata are signed, and a deb is checked by its hash in the signed index; compare the fingerprints of the key with [security.md](security.md#package-signing) before you trust it.

```sh
# Debian, Ubuntu
curl -fsSLO https://pkg.werbot.com/gpg.key
gpg --show-keys --fingerprint --with-subkey-fingerprint gpg.key    # compare it
sudo install -D -m 0644 gpg.key /etc/apt/keyrings/werbot.asc
echo 'deb [signed-by=/etc/apt/keyrings/werbot.asc] https://pkg.werbot.com/apt stable main' | sudo tee /etc/apt/sources.list.d/werbot.list
sudo apt-get update && sudo apt-get install werbot=1.3.1
```

```sh
# Rocky, RHEL, CentOS, Fedora
curl -fsSLO https://pkg.werbot.com/gpg.key
gpg --show-keys --fingerprint --with-subkey-fingerprint gpg.key    # compare it
sudo install -D -m 0644 gpg.key /etc/pki/rpm-gpg/RPM-GPG-KEY-werbot
```

Then write `/etc/yum.repos.d/werbot.repo` and run `sudo dnf install werbot-1.3.1`:

```ini
[werbot]
name=Werbot
baseurl=https://pkg.werbot.com/rpm/$basearch
enabled=1
gpgcheck=1
repo_gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-werbot
```

The package holds `/usr/bin/werbot-server`, `/usr/bin/werbot`, the unit `werbot-gateway.service` and the directory `/etc/werbot`. It depends on `ca-certificates` and on the tools that make the user (`passwd` on Debian and Ubuntu, `shadow-utils` on Rocky), and it creates the user `werbot`. It does not start the service. Its version is the server version, for example `1.3.1`. Packages exist from 1.3.0 on. The repository keeps every release, so an older version of your N-2 window stays installable too. For an Enterprise server take the newest package of its minor release: `apt-cache madison werbot` or `dnf list --showduplicates werbot` lists the versions. For a gateway of 1.1 or 1.2 use [Docker](#docker).

To start the gateway, write the environment file, then enable the unit. The unit has `EnvironmentFile=/etc/werbot/gateway.env` and sets the data directory `/var/lib/werbot/gateway` itself:

```sh
sudo sh -c 'umask 077; printf "%s\n" "WERBOT_GATEWAY_SERVER_URL=https://werbot.example.com" "WERBOT_GATEWAY_JOIN_TOKEN=wjt_..." > /etc/werbot/gateway.env'
sudo systemctl enable --now werbot-gateway
```

Remove the token line when the instance shows online. Other settings of the gateway ([configuration.md](configuration.md#gateway-werbot-server-gateway)) go into the same file, for example the two that depend on the memory of the machine ([scaling.md](scaling.md#resources)):

```sh
# a gateway with 1 GiB of memory
# GOMEMLIMIT=920MiB
# WERBOT_GATEWAY_MAX_SESSIONS_PER_USER=100
```

The unit stops within `TimeoutStopSec=60`: the drain of 30 s plus up to 20 s to write the rest of the recordings and to deliver the session ends. A longer `WERBOT_GATEWAY_DRAIN_TIMEOUT` needs a drop-in with a larger value.

A command without a version installs the newest release, and so does a system-wide `apt upgrade` or `dnf upgrade`. It can move the gateway past the servers, which is not supported ([gateway.md](gateway.md#versions)), and it restarts a running gateway. To keep the version, hold the package:

```sh
sudo apt-mark hold werbot            # Debian, Ubuntu
sudo dnf versionlock add werbot      # Rocky, RHEL, CentOS, Fedora
```

On Rocky, RHEL and CentOS `versionlock` comes with the package `python3-dnf-plugin-versionlock`. Lift the hold before every [upgrade](#upgrade), also one with the script: it does not override a hold, so it fails or keeps the installed version.

The packages hold the Community gateway. A pool with Enterprise modules needs [Docker](#docker) or [Helm](#helm): an Enterprise server makes the script install the Community package, and sessions that need a module are then refused. The pool shows as degraded only when it also has online Enterprise instances ([enterprise.md](enterprise.md#mixed-gateway-pools)).

`apt-get remove werbot` and `dnf remove werbot` stop and disable the service. They leave the user `werbot`, `/etc/werbot` and `/var/lib/werbot`, so a later install takes the identity over. The instance shows online for about 45 s after the removal. To remove everything, remove the package, then run `userdel werbot` and `rm -rf /etc/werbot /var/lib/werbot`, and delete the instance on the Gateways page.

## Docker

```sh
docker run -d --name werbot-gateway --restart unless-stopped \
  -v werbot-gateway:/var/lib/werbot \
  -e WERBOT_GATEWAY_SERVER_URL=https://werbot.example.com \
  -e WERBOT_GATEWAY_JOIN_TOKEN=wjt_... \
  ghcr.io/werbot/werbot:v1.3.1 gateway
```

Use the image of your server's version: `ghcr.io/werbot/werbot` for Community, `ghcr.io/werbot/werbot-ee` for Enterprise. The volume keeps the identity, the pool host key and the recording spool. The token sits in the environment of the container and in your shell history, so use a single-use token. For a Compose file see [gateway.md](gateway.md#enroll-a-gateway).

Docker stops a container after 10 s unless you say more. Use `docker stop -t 60 werbot-gateway` so sessions can drain. To try again after a failed start, run `docker rm -f werbot-gateway` and `docker volume rm werbot-gateway` first. This deletes that gateway and its data.

## Helm

```sh
helm install werbot-gateway oci://ghcr.io/werbot/charts/werbot-gateway --version 1.3.1 \
  --set serverURL=https://werbot.example.com --set joinToken=wjt_...
```

The chart starts a `StatefulSet` of gateways and, for `joinToken`, a Secret. It has no Service: clients reach the gateway through the server relay. Values:

| Value | Default | Meaning |
| --- | --- | --- |
| `serverURL` | none, required | Address of the server. |
| `joinToken` | none | Join token. Set it or `existingSecret`, not both. |
| `existingSecret` | none | A Secret with the key `WERBOT_GATEWAY_JOIN_TOKEN`. |
| `image.repository`, `image.tag` | `ghcr.io/werbot/werbot`, `v<chart version>` | Enterprise: `ghcr.io/werbot/werbot-ee` and `--set image.tag=v<server version>`, without `--version`. |
| `replicas` | `1` | Every replica enrolls on its own, so the token needs `max_uses` of at least this number. |
| `persistence.size` | `2Gi` | Volume per replica. Kubernetes does not let `helm upgrade` change it. |
| `resources` | none | Pod resources. |
| `extraEnv` | none | More [variables of the gateway](configuration.md#gateway-werbot-server-gateway), for example `--set 'extraEnv[0].name=WERBOT_GATEWAY_MAX_SESSIONS_PER_USER' --set-string 'extraEnv[0].value=0'`. Set `GOMEMLIMIT` the same way when the pod has a memory limit: 90% of it (a 1 GiB limit gives `920MiB`), except `1400MiB` at 2 GiB ([scaling.md](scaling.md#resources)). |

- A token given with `--set` stays in the Helm release and in your shell history. Put it in a Secret and pass `existingSecret` to keep it out.
- The token is spent on the first start. A pod that was down until its certificate expired (8 to 24 hours, depending on its last renewal) needs a new token.
- `helm uninstall` keeps the volume, and a new install over it keeps the old identity and ignores the new token while that certificate is valid. Delete the volume first: `kubectl delete pvc -l app.kubernetes.io/instance=<release>`.
- Charts exist for releases only (`x.y.z`). The command for a release candidate has no `--version` and sets `image.tag`, so it finds no chart until the first release that carries one.
- Verify the chart with the identity of the release workflow, using the version without `v`: [security.md](security.md#verifying-releases).

<a id="with-host"></a>

## Add the machine as an SSH host

`--with-host <token>` also makes the machine a resource of the pool, with `werbot host enroll` ([ssh-ca.md](ssh-ca.md#enroll-a-host)). The token is a host join token (Resources, Hosts, Join tokens; the Add gateway page makes one when you tick the box). The resource gets the name `--host-name` and the login `--host-login`, port 22, and it requires the host certificate.

- The address of the resource is the address or the full host name of the machine, never `localhost`. Every gateway instance of the pool dials it, so each one must reach it. A private address works only for gateways in the same network.
- A machine counts as one host by its sshd host key. A clone of a machine has the same key, so the second `--with-host` makes no resource. Make new host keys on each clone before you run the script: remove `/etc/ssh/ssh_host_*`, run `sudo ssh-keygen -A` and restart sshd (`ssh` on Debian and Ubuntu, `sshd` on Rocky).
- Needs a running sshd with a valid configuration (the script runs `sshd -t` first). The script changes the `sshd_config` and reloads sshd. When the gateway runs but this step fails, the script prints the `werbot host enroll` command to run by hand.
- A name already used by another resource stops it: choose another with `--host-name`.

## Upgrade

Upgrade the servers first, then the gateways one instance at a time ([upgrading.md](upgrading.md#upgrade-a-cluster)). A gateway runs the server's version or one of the two minor releases before it ([gateway.md](gateway.md#versions)).

- Script: run the command again with a token (every run needs one; an enrolled machine does not spend it). Add `--version` for another version than the server's. It restarts the gateway. If you hold the package, lift the hold first.
- Packages: install the version of the servers by name, as below. The package restarts a running gateway.
- Docker: pull the new image, `docker stop -t 60 werbot-gateway && docker rm werbot-gateway`, then run the command again with the same volume. The identity needs no token.
- Helm: `helm upgrade werbot-gateway oci://ghcr.io/werbot/charts/werbot-gateway --version <version> --reuse-values`. On Enterprise leave out `--version`, as the install does, and add `--set image.tag=v<server version>`.

Packages, with servers on 1.4.0; leave out the first and the last command if you do not [hold](#packages) the package:

```sh
# Debian, Ubuntu
sudo apt-mark unhold werbot
sudo apt-get update && sudo apt-get install werbot=1.4.0
sudo apt-mark hold werbot
```

```sh
# Rocky, RHEL, CentOS, Fedora
sudo dnf versionlock delete werbot
sudo dnf install --refresh werbot-1.4.0
sudo dnf versionlock add werbot
```

Every restart ends the sessions that are still open on that instance after the drain time.
