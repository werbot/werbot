#!/bin/sh
# Installs a Werbot gateway on this machine and connects it to its pool:
#
#   curl -fsSL https://werbot.example.com/install.sh | sudo sh -s -- --token <token>
#
# Every Werbot server serves this file at /install.sh and fills in its URL, its version and the public
# key of the package repository. The script checks everything it can before the first change, then adds
# the signed repository, installs the package werbot, writes /etc/werbot/gateway.env, starts
# werbot-gateway.service and waits for its connection to the server. It is safe to run again.
# Exit codes: 0 done, 1 refused or failed, 2 usage.
#
# The script passes a join token to no command as an argument and prints none. The command line that
# starts the script shows it (ps, shell history, the log of sudo); --token-file avoids that.
set -eu
umask 077
LC_ALL=C # [a-z] is ASCII, messages are the ones this script looks for
export LC_ALL
unset SUDO_COMMAND token host_token # every command would inherit the token of SUDO_COMMAND

# Version x.y.z, or x.y for the newest package of this minor, or empty for the newest one.
WERBOT_URL='@WERBOT_URL@'
WERBOT_VERSION='@WERBOT_VERSION@'
WERBOT_KEY='@WERBOT_KEY@'

UNIT=werbot-gateway
ENV_FILE=/etc/werbot/gateway.env
DATA_DIR=/var/lib/werbot/gateway
STATE_FILE=$DATA_DIR/gateway.json # written last by an enrollment
APT_KEY=/etc/apt/keyrings/werbot.asc
APT_LIST=/etc/apt/sources.list.d/werbot.list
YUM_KEY=/etc/pki/rpm-gpg/RPM-GPG-KEY-werbot
YUM_REPO=/etc/yum.repos.d/werbot.repo

say() { printf '%s\n' "install.sh: $*" >&2; }
die() { say "$*"; exit 1; }

usage() {
	say "$*"
	cat >&2 <<EOT

usage: curl -fsSL <server>/install.sh | sudo sh -s -- --token <token> [options]

  --token <token>       join token of the gateway pool (wjt_...)
  --token-file <path>   read the join token from a file instead
  --with-host <token>   also add this machine as an SSH host, with this host token (wht_...)
  --host-login <login>  login of the SSH host (default: the user who runs sudo, or root)
  --host-name <name>    resource name of the SSH host (default: the short host name)
  --ssh-addr <addr>     SSH listen address of the gateway (default: :2222)
  --repo <url>          package repository, https:// or file:// (default: https://pkg.werbot.com)
  --repo-key <path>     public key file (ASCII armor) of a repository that Werbot did not sign
  --version <x.y.z>     gateway version (default: the version of the server)
EOT
	exit 2
}

# plain <value>: no character that means something to apt, dnf, systemd or a line of their files.
plain() {
	case $1 in
	*[!]A-Za-z0-9._~:/[-]*) return 1 ;;
	esac
}

# is_token <prefix> <value>
is_token() { [ "$2" != "${2#"$1"?}" ] && plain "$2"; }

# resource_name <host name>: its first label as a resource name, [a-z0-9-], at most 63.
resource_name() {
	printf '%s' "${1%%.*}" | tr '[:upper:]' '[:lower:]' | tr -c 'a-z0-9-' '-' | cut -c1-63
}

parse_args() {
	while [ $# -gt 0 ]; do
		case $1 in
		--token | --token-file | --with-host | --host-login | --host-name | --ssh-addr | --repo | --repo-key | --version) ;;
		--*[!a-z-]* | [!-]* | -[!-]* | '') usage "unexpected argument (not shown, it may hold a token); write --option value" ;;
		*) usage "unknown option $1" ;;
		esac
		case ${2:-} in '' | -*) usage "$1 needs a value" ;; esac
		case $1 in
		--token) token=$2 ;;
		--token-file) token_file=$2 ;;
		--with-host) host_token=$2 ;;
		--host-login) host_login=$2 ;;
		--host-name) host_name=$2 ;;
		--ssh-addr) ssh_addr=$2 ;;
		--repo) repo=${2%/} ;;
		--repo-key) repo_key=$2 ;;
		--version) version=$2 ;;
		esac
		shift 2
	done
}

check_args() {
	[ -n "$token$token_file" ] || usage "missing --token"
	[ -z "$token" ] || [ -z "$token_file" ] || usage "use --token or --token-file, not both"
	[ -z "$token" ] || is_token wjt_ "$token" || usage "the value of --token is not a gateway token (wjt_...)"
	plain "$ssh_addr$repo$version" || usage "a value of --ssh-addr, --repo or --version has characters that do not belong there"
	case ${ssh_addr:-:2222} in *:[0-9]*) ;; *) usage "--ssh-addr: want <address>:<port> or :<port>" ;; esac
	case $repo in https://?* | file:///?*) ;; *) usage "--repo: want an https:// or file:// URL" ;; esac
	case ${version:-0.0.0} in *[!0-9.]* | *.*.*.*) usage "--version: want x.y.z" ;; [0-9]*.[0-9]*.[0-9]*) ;; *) usage "--version: want x.y.z" ;; esac
}

# check_host: the options of --with-host and their defaults.
check_host() {
	[ -n "$host_token$host_login$host_name" ] || return 0
	[ -n "$host_token" ] || usage "--host-login and --host-name need --with-host"
	is_token wht_ "$host_token" || usage "the value of --with-host is not a host token (wht_...)"
	host_login=${host_login:-${SUDO_USER:-root}}
	case $host_login in *"'"*) usage "--host-login: a login has no quote" ;; esac
	host_name=${host_name:-$(resource_name "$(uname -n)")}
	[ "${host_name:-?}" = "$(resource_name "$host_name")" ] || usage "--host-name: want 1 to 63 characters a-z, 0-9 and -"
}

# check_server: what the server put into this copy. The gateway takes http:// from this machine only,
# an enrollment carries secrets.
check_server() {
	[ -n "$WERBOT_KEY$repo_key" ] || die "this server was built without the key of the package repository: install the gateway with Docker or Helm, or name the key of your own repository with --repo-key"
	plain "$WERBOT_URL" || die "cannot use the server URL $WERBOT_URL"
	case $WERBOT_URL in
	https://?*) return 0 ;;
	http://?*) ;;
	*) die "no server URL in this copy: download install.sh from your Werbot server" ;;
	esac
	host=${WERBOT_URL#http://}
	host=${host%%/*}
	case $host in
	localhost | localhost:* | '[::1]' | '[::1]:'*) return 0 ;;
	*[!0-9.:]*) ;;
	127.*) return 0 ;;
	esac
	die "the server URL $WERBOT_URL sends secrets in clear text: set WERBOT_WEB_URL of the server to an https:// address"
}

# check_system: root and what the installation needs. Sets family, source_file and key_file.
check_system() {
	[ "$(id -u)" = 0 ] || die "run as root (sudo)"
	# shellcheck source=/dev/null
	ids=$([ ! -r /etc/os-release ] || . /etc/os-release; echo "${ID:-unknown} ${ID_LIKE:-}")
	family=''
	for id in $ids; do
		case $id in
		debian | ubuntu) family=deb source_file=$APT_LIST key_file=$APT_KEY ;;
		rhel | fedora | centos | rocky) family=rpm source_file=$YUM_REPO key_file=$YUM_KEY ;;
		esac
	done
	[ -n "$family" ] || die "unsupported distribution ${ids%% *}; see $WERBOT_URL"
	[ -d /run/systemd/system ] || die "systemd does not run on this machine; see $WERBOT_URL"
	[ "$family" = deb ] || command -v dnf >/dev/null || die "dnf is not installed; see $WERBOT_URL"
}

# check_unit: a unit file of the administrator wins over the packaged one, so its gateway would be
# restarted and stopped here. Drop-ins (UNIT.service.d) are fine.
check_unit() {
	systemctl daemon-reload # a unit file that systemd has not read yet counts too
	file=$(systemctl show -p FragmentPath --value "$UNIT")
	case $file in
	'' | /usr/lib/systemd/* | /lib/systemd/*) ;;
	*) die "$file replaces the unit of the package: move it away and run again (own settings belong in /etc/systemd/system/$UNIT.service.d/*.conf), or keep your gateway as it is" ;;
	esac
}

read_files() {
	[ -z "$token_file" ] || token=$(tr -d '[:space:]' <"$token_file") || die "cannot read $token_file"
	is_token wjt_ "$token" || die "$token_file holds no gateway token (wjt_...)"
	key=$WERBOT_KEY
	[ -z "$repo_key" ] || key=$(cat "$repo_key") || die "cannot read $repo_key"
	[ "$key" != "${key#*-----BEGIN PGP PUBLIC KEY BLOCK-----}" ] || die "${repo_key:-the key of this server} holds no public key in ASCII armor"
}

# check_identity: a gateway with an identity ignores the token. Token (after the dot) and ca.crt name the
# CA of their server; an address can change, the CA stays. A cut token must not cost the identity.
check_identity() {
	pin=${token#*.} ca=$(sed '/^-----/d' "$DATA_DIR/ca.crt" 2>/dev/null | base64 -d | sha256sum | cut -d' ' -f1)
	[ ! -s "$STATE_FILE" ] || [ "${#pin}" != 64 ] || [ "$pin" = "$ca" ] ||
		die "this gateway belongs to another Werbot server ($(state tunnel_url)): to move it here, remove $STATE_FILE and run again"
}

# installed: the version of the package, empty without one.
installed() {
	if [ "$family" = deb ]; then dpkg-query -W -f '${db:Status-Status} ${Version}\n' werbot
	else rpm -q --qf 'installed %{VERSION}\n' werbot; fi 2>/dev/null | sed -n 's/^installed //p'
}

# pick_version: without --version the package follows the server, but never down.
pick_version() {
	named=$version want=${version:-$WERBOT_VERSION} have=$(installed)
	same=$have version=$want
	if [ -n "$want" ] && [ "$want" = "${want#*.*.}" ]; then # x.y
		same=$(printf '%s' "$have" | cut -d. -f1,2) version="$want.*"
	fi
	if [ -n "$have" ] && [ -z "$named" ] && [ -n "$want" ] &&
		[ "$(printf '%s\n' "$want" "$same" | sort -V | tail -n 1)" != "$want" ]; then
		die "werbot $have is installed and newer than this server ($want): name the version you want, --version $have keeps it"
	fi
}

# check_sshd: werbot host enroll changes sshd_config and reloads sshd, both need a running one. With
# ssh.socket (Ubuntu) the service starts at the first connection only: start it now.
check_sshd() {
	if systemctl is-active --quiet ssh.socket; then systemctl start ssh.service || :; fi
	systemctl is-active --quiet ssh.service sshd.service || die "--with-host needs a running SSH server (sshd)"
	out=$(sshd -t 2>&1) || die "sshd refuses its own configuration, repair it before --with-host: $out"
}

apt_get() {
	DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=120 \
		-o Acquire::AllowInsecureRepositories=false -o APT::Get::AllowUnauthenticated=false "$@"
}

# update_deb: reads this repository only. The lock timeout of apt does not cover the package lists,
# and a new machine often runs its own update.
update_deb() {
	tries=24
	until out=$(apt_get -o APT::Update::Error-Mode=any -o Dir::Etc::sourcelist="$APT_LIST" -o Dir::Etc::sourceparts=- \
		-o APT::Get::List-Cleanup=0 update 2>&1); do
		tries=$((tries - 1))
		if [ "$tries" = 0 ] || [ "$out" = "${out%/lists/lock*}" ]; then
			say "$out"
			return 1
		fi
		sleep 5
	done
}

install_deb() {
	printf '%s\n' "deb [signed-by=$APT_KEY] $repo/apt stable main" >"$APT_LIST" &&
		update_deb &&
		apt_get install -y ${named:+--allow-downgrades} "werbot${version:+=$version}"
}

install_rpm() {
	cat >"$YUM_REPO" <<EOT || return 1
[werbot]
name=Werbot
baseurl=$repo/rpm/\$basearch
enabled=1
gpgcheck=1
repo_gpgcheck=1
gpgkey=file://$YUM_KEY
EOT
	dnf -y --repo=werbot --refresh install "werbot${version:+-$version}"
}

# install_package: cleanup puts the earlier repository back when this fails; a repository that does
# not work would break every later update of the machine.
install_package() {
	old_key='' old_source=''
	[ ! -e "$key_file" ] || old_key=$(cat "$key_file")
	[ ! -e "$source_file" ] || old_source=$(cat "$source_file")
	undo=repository
	trap cleanup EXIT
	trap 'say "interrupted"; exit 1' HUP INT TERM
	# umask 022: package scripts and the package manager expect it
	(umask 022 && mkdir -p "${key_file%/*}" && printf '%s\n' "$key" >"$key_file" && "install_$family") ||
		die "cannot install werbot${version:+ $version} from $repo"
	undo=''
}

# put_back <file> <content>: no content, no file
put_back() { if [ -n "$2" ]; then printf '%s\n' "$2" >"$1"; else rm -f "$1"; fi; }

# env_without <A|B>: gateway.env without the variables WERBOT_GATEWAY_A and _B.
env_without() { [ ! -e "$ENV_FILE" ] || grep -Ev "^[[:space:]]*WERBOT_GATEWAY_($1)=" "$ENV_FILE" || :; }

# save_env: replaces gateway.env by the standard input, mode 0600.
save_env() { cat >"$ENV_FILE.new" && mv -f "$ENV_FILE.new" "$ENV_FILE"; }

# write_env: the token goes in on every run. An enrolled gateway does not use it; one with an expired
# or damaged identity enrolls again. Other settings of the file stay.
write_env() {
	{
		env_without "SERVER_URL|DATA_DIR|JOIN_TOKEN${ssh_addr:+|SSH_ADDR}"
		printf '%s\n' "WERBOT_GATEWAY_SERVER_URL=$WERBOT_URL" "WERBOT_GATEWAY_DATA_DIR=$DATA_DIR" \
			"WERBOT_GATEWAY_JOIN_TOKEN=$token" ${ssh_addr:+"WERBOT_GATEWAY_SSH_ADDR=$ssh_addr"}
	} | save_env
}

forget_token() { env_without JOIN_TOKEN | save_env || say "remove WERBOT_GATEWAY_JOIN_TOKEN from $ENV_FILE yourself"; }

# cleanup runs at every exit, also after a signal, and takes back what is not finished. The
# settings of a gateway that does not serve go back; with an identity it starts again.
cleanup() {
	trap '' EXIT HUP INT TERM
	[ "$undo" != repository ] || { put_back "$key_file" "$old_key" && put_back "$source_file" "$old_source"; }
	[ "$undo" = start ] || return 0
	forget_token
	if [ -n "$serves" ] || logged_now 'gateway: serving'; then return 0; fi
	printf '%s\n' "$old_env" | save_env || :
	if enrolled; then
		systemctl reset-failed "$UNIT" 2>/dev/null || :
		systemctl restart "$UNIT" || :
	else # without an identity and a token it would fail and restart for ever
		systemctl disable --now "$UNIT" || :
	fi
}

# logged_since <text>: in the journal of the unit since start_gateway began.
logged_since() { journalctl -u "$UNIT" --since "@$started" --no-pager 2>/dev/null | grep -qF "$1"; }
# logged_now <text>: in the journal of the process that runs now, if this run started it.
logged_now() {
	now=$(invocation)
	[ "$now" != "$earlier" ] && journalctl "_SYSTEMD_INVOCATION_ID=$now" --no-pager 2>/dev/null | grep -qF "$1"
}
invocation() { systemctl show -p InvocationID --value "$UNIT"; }

# enrolled: the machine has an identity, and the gateway did not refuse it.
enrolled() { [ -s "$STATE_FILE" ] && ! logged_since 'saved identity is unusable'; }

# state <field> of gateway.json
state() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$STATE_FILE"; }

# wait_connected: at most 60 s until the running gateway has its tunnel to the server.
wait_connected() {
	tries=30
	while [ "$tries" -gt 0 ]; do
		tries=$((tries - 1))
		sleep 2
		if systemctl is-active --quiet "$UNIT" && logged_now 'tunnel: connected'; then return 0; fi
	done
	return 1
}

start_gateway() {
	before=$(cat "$STATE_FILE" 2>/dev/null) || before=''
	old_env=$(env_without JOIN_TOKEN) earlier=$(invocation) started=$(date +%s) serves=''
	undo=start
	write_env
	systemctl reset-failed "$UNIT" 2>/dev/null || : # the starts of earlier runs count towards the start limit
	systemctl enable "$UNIT" || die "cannot enable $UNIT.service"
	if systemctl restart "$UNIT" && wait_connected; then serves=1; fi
	! enrolled || [ "$before" != "$(cat "$STATE_FILE")" ] ||
		say "this gateway was enrolled already: it did not use the join token, which stays valid until it expires. To move it to another server or pool, remove $STATE_FILE and run again"
	if [ -n "$serves" ]; then forget_token; return 0; fi
	! logged_now 'gateway: serving' ||
		die "the gateway is enrolled but has no connection to the server: check that this machine reaches $(state tunnel_url) (TCP). The service keeps trying and needs no new token"
	# an enrollment ends after 30 s: a first process that still runs has an identity
	if systemctl is-active --quiet "$UNIT" && [ "$(systemctl show -p NRestarts --value "$UNIT")" = 0 ]; then
		serves=1
		die "the service runs, but its journal does not show the connection (journald without storage, or WERBOT_LOG_LEVEL above info): check $WERBOT_URL/resources/gateways"
	fi
	say "gateway did not start; see journalctl -u $UNIT"
	! logged_since 'address already in use' || say "its SSH port is taken: add --ssh-addr with a free one, for example --ssh-addr :2022"
	if enrolled; then
		[ -z "$have" ] || [ "$have" = "$(installed)" ] || say "the package has changed: --version $have goes back"
		die "the gateway starts again with the settings it had before: check $WERBOT_URL/resources/gateways"
	fi
	die "the join token is no longer in $ENV_FILE: create a new token and run the command again"
}

# in_hosts <name>: the gateway is a static binary. It finds a name in /etc/hosts and DNS, not through
# the name services of this machine.
in_hosts() {
	awk -v name="$1" '{ sub(/#.*/, ""); for (i = 2; i <= NF; i++) if (tolower($i) == tolower(name)) found = 1 }
		END { exit !found }' /etc/hosts
}

# add_host: registers this machine in the pool of its gateway. The first name of the certificate is
# the address of the resource; without --principal that is the full host name.
add_host() {
	set -- --server "$WERBOT_URL" --register --name "$host_name" --pool "$(state gateway_id)"
	fqdn=$(hostname -f 2>/dev/null) || fqdn=$(uname -n)
	addr=$(hostname -I 2>/dev/null) || addr=
	addr=${addr%% *}
	[ -z "$addr" ] || in_hosts "$fqdn" || set -- "$@" --principal "$addr" --principal "$fqdn"
	# umask 022 as on a call by hand: sshd reads what the command writes
	if out=$(umask 022 && printf '%s' "$host_token" | werbot host enroll --token-file - --login "$host_login" "$@" 2>&1); then
		printf '%s\n' "$out" "SSH host ready: resource $host_name (a host added before keeps its name)."
		return 0
	fi
	say "$out"
	[ "$out" = "${out#*resource name already used}" ] || say "the name $host_name is taken: choose another one with --host-name (--name below)"
	say "the gateway runs, but adding this machine as an SSH host is not finished. Save a host token to a file and run as root:"
	printf '%s\n' "werbot host enroll --token-file <file> --login '$host_login' $*" >&2
	exit 1
}

main() {
	token='' token_file='' host_token='' host_login='' host_name='' ssh_addr='' version='' repo_key='' undo=''
	repo=https://pkg.werbot.com
	parse_args "$@"
	check_args
	check_host
	check_server
	check_system
	check_unit
	read_files
	check_identity
	pick_version
	[ -z "$host_token" ] || check_sshd
	install_package
	start_gateway
	undo=''
	[ -z "$host_token" ] || add_host
	printf '%s\n' "$(uname -n): $(werbot-server version)" "Gateway connected. Next: open $WERBOT_URL/resources/gateways"
}

# The last line starts the work, so a download that stops early runs nothing. No command reads the
# rest of the script from the standard input.
main "$@" </dev/null
