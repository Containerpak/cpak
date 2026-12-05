#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
work=$(mktemp -d)
runtime="/run/user/$(id -u)"
broker_runtime="/tmp/cpak-$(id -u)"
manifests="$work/manifests"
web="$work/web"
manifest_host=cpak.test
mkdir -p "$runtime" "$manifests" "$web"
chmod 0700 "$runtime"

cleanup() {
	status=$?
	if [ "$status" -ne 0 ]; then
		for log in "$work"/*.log "$runtime"/cpak/*/*.log "$CPAK_INSTALLATION_PATH"/store/containers/*/state/*.log; do
			if [ -f "$log" ] && [ "$(wc -c <"$log")" -lt 1048576 ]; then
				echo "===== $log =====" >&2
				cat "$log" >&2
			fi
		done
	fi
	if [ -n "${cpak:-}" ]; then
		for origin in ${installed_origins:-}; do
			timeout -k 2s 5s "$cpak" stop "$origin" >/dev/null 2>&1 || true
		done
	fi
	if [ -n "${browser_client_pid:-}" ]; then
		kill "$browser_client_pid" 2>/dev/null || true
	fi
	if [ -n "${uri_client_pid:-}" ]; then
		kill "$uri_client_pid" 2>/dev/null || true
	fi
	if [ -n "${dns_pid:-}" ]; then
		sudo kill "$dns_pid" 2>/dev/null || true
	fi
	for pid in ${service_pids:-}; do
		kill "$pid" 2>/dev/null || true
	done
	if [ "${host_files_replaced:-false}" = true ]; then
		restore_host_files || true
	fi
	if [ "${resolver_mount_active:-false}" = true ]; then
		sudo umount /etc/resolv.conf 2>/dev/null || true
	fi
	if [ "$status" -eq 0 ]; then
		rm -rf "$work"
	fi
	return "$status"
}
trap cleanup EXIT INT TERM

export XDG_RUNTIME_DIR="$runtime"
export WAYLAND_DISPLAY=wayland-cpak-integration
export XDG_CURRENT_DESKTOP=GNOME
export CPAK_INSTALLATION_PATH="$work/cpak"
export CPAK_OPTS_FILE="$work/no-config.json"
export CPAK_REGISTRY_AUTH_FILE="$work/registry-auth.json"

openssl req -x509 -newkey rsa:2048 -nodes \
	-keyout "$work/server.key" \
	-out "$work/server.crt" \
	-days 1 \
	-subj /CN=cpak.test \
	-addext "subjectAltName=DNS:cpak.test,DNS:api.github.com,DNS:localhost,IP:127.0.0.1" >/dev/null 2>&1
sudo install -m 0644 "$work/server.crt" /usr/local/share/ca-certificates/cpak-integration.crt
sudo update-ca-certificates >/dev/null
printf '127.0.0.1 cpak.test api.github.com\n' | sudo tee -a /etc/hosts >/dev/null
cat >"$work/bluez.conf" <<'EOF'
<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-BUS Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <policy user="root">
    <allow own="org.bluez"/>
  </policy>
</busconfig>
EOF
sudo install -m 0644 "$work/bluez.conf" /etc/dbus-1/system.d/cpak-integration-bluez.conf
sudo busctl --system call org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus ReloadConfig

printf 'ready\n' > "$web/ready"
metadata="$work/images.json"
"$root/out/cpak-integration-registry" --probe "$root/out/cpak-integration-probe" --shell /bin/busybox --metadata "$metadata" >"$work/registry.log" 2>&1 &
service_pids="$!"
for attempt in $(seq 1 100); do
	if curl -fsS http://127.0.0.1:5000/v2/ >/dev/null; then
		break
	fi
	if [ "$attempt" -eq 100 ]; then
		echo "registry did not become ready" >&2
		exit 1
	fi
	sleep 0.1
done

python3 - "$manifests" "$manifest_host" "$metadata" <<'PY'
import json
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
manifest_host = sys.argv[2]
digests = json.loads(pathlib.Path(sys.argv[3]).read_text(encoding="utf-8"))
schema = "https://raw.githubusercontent.com/Containerpak/cpak/v2/schema/manifest-v3.json"


def write(name, title, image="probe", override=None, dependencies=None, addons=None, provider=None, desktop_entries=None):
    policy = {
        "filesystem": [],
        "network": False,
        "hostNetwork": False,
        "bluetooth": False,
        "socketWayland": False,
        "asRoot": False,
    }
    policy.update(override or {})
    manifest = {
        "$schema": schema,
        "manifest_version": "3.0",
        "name": title,
        "description": "cpak runtime integration fixture.",
        "version": "1.0.0",
        "image": f"localhost:5000/{image}@{digests[image]}",
        "binaries": ["/usr/local/bin/cpak-integration-probe"],
        "desktop_entries": desktop_entries or [],
        "dependencies": dependencies or [],
        "addons": addons or [],
        "idle_time": 0,
        "override": policy,
    }
    if provider:
        manifest["addon_provider"] = provider
    path = root / "integration" / name / "raw" / "main"
    path.mkdir(parents=True)
    (path / "cpak.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")


write("desktop", "Desktop probe", override={"socketWayland": True}, desktop_entries=["/usr/share/applications/cpak-integration.desktop"])
write(
    "browser",
    "Browser probe",
    image="browser",
    override={"socketWayland": True},
    desktop_entries=["/usr/share/applications/cpak-integration-browser.desktop"],
)
write("uri", "URI probe", override={"socketWayland": True, "openURI": True})
write("working-directory", "Working directory probe", override={
    "filesystem": [{"path": "home/cpak-working-directory", "access": "read-only"}],
})
write("session-bus", "Session bus probe", override={"sessionBus": {"own": ["org.example.CpakIntegration.*"]}})
write("bluetooth", "Bluetooth probe", override={"network": True, "bluetooth": True})
write("loopback", "Loopback probe", override={"network": True, "hostNetwork": True})
write("network", "Network probe", override={"network": True})
write("network-disabled", "Network-disabled probe")
write("private", "Private package probe", image="private")
write(
    "guest-environment",
    "Guest environment probe",
    image="locale-app",
    override={"env": ["LANG=C.UTF-8", "LC_ALL=C.UTF-8"]},
)
write("nested-sandbox", "Nested sandbox probe", override={"userNamespaces": True})
write("nested-sandbox-disabled", "Blocked nested sandbox probe")
write("environment", "Environment probe", override={"asRoot": True})
write("dependency", "Dependency probe", image="dependency")
write(
    "dependency-main",
    "Dependency consumer",
    dependencies=[{"origin": f"{manifest_host}/integration/dependency", "mode": "layer"}],
)
write(
    "addon",
    "Addon probe",
    image="addon",
    provider={
        "id": "integration",
        "slot": "integration.fixture",
        "mode": "exclusive",
        "exports": {"environment": ["CPAK_INTEGRATION_ADDON=present"]},
    },
)
write("addon-main", "Addon consumer", addons=[f"{manifest_host}/integration/addon"])
PY

cat >"$CPAK_REGISTRY_AUTH_FILE" <<'EOF'
{"records":[{"origin":"github.com/integration/private","source_host":"github.com","registry":"localhost:5000","repository":"private","username":"github-user","password":"source-secret"}]}
EOF
chmod 0600 "$CPAK_REGISTRY_AUTH_FILE"

sudo python3 "$root/https_server.py" --cert "$work/server.crt" --key "$work/server.key" --directory "$manifests" --port 443 --github-token source-secret --github-manifest "$manifests/integration/private/raw/main/cpak.json" >"$work/manifests.log" 2>&1 &
service_pids="$service_pids $!"
python3 -m http.server 18080 --bind 0.0.0.0 --directory "$web" >"$work/http.log" 2>&1 &
service_pids="$service_pids $!"
weston --backend=headless-backend.so --socket="$WAYLAND_DISPLAY" --idle-time=0 >"$work/weston.log" 2>&1 &
service_pids="$service_pids $!"
stale_wayland_display=wayland-cpak-stale
weston --backend=headless-backend.so --socket="$stale_wayland_display" --idle-time=0 >"$work/weston-stale.log" 2>&1 &
service_pids="$service_pids $!"
sudo "$root/out/cpak-integration-probe" bluez-mock >"$work/bluez.log" 2>&1 &
service_pids="$service_pids $!"

for endpoint in "https://$manifest_host/integration/desktop/raw/main/cpak.json" http://127.0.0.1:18080/ready; do
	for attempt in $(seq 1 100); do
		if curl -fsS "$endpoint" >/dev/null; then
			break
		fi
		if [ "$attempt" -eq 100 ]; then
			echo "service did not become ready: $endpoint" >&2
			exit 1
		fi
		sleep 0.1
	done
done
if ! curl -fsS -H 'Authorization: Bearer source-secret' https://api.github.com/repos/integration/private >/dev/null; then
	echo "private GitHub fixture did not become ready" >&2
	exit 1
fi
for attempt in $(seq 1 100); do
	if [ -S "$runtime/$WAYLAND_DISPLAY" ] && [ -S "$runtime/$stale_wayland_display" ] && busctl --system call org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus NameHasOwner s org.bluez | grep -q 'true'; then
		break
	fi
	if [ "$attempt" -eq 100 ]; then
		echo "desktop or Bluetooth fixture did not become ready" >&2
		exit 1
	fi
	sleep 0.1
done

cpak="$root/out/cpak"
restriction=/proc/sys/kernel/apparmor_restrict_unprivileged_userns
if [ ! -r "$restriction" ] || [ "$(cat "$restriction")" != 1 ]; then
	echo "Ubuntu AppArmor user namespace restriction is not active" >&2
	exit 1
fi
set +e
"$cpak" doctor --json >"$work/doctor-before-apparmor.json" 2>"$work/doctor-before-apparmor.log"
doctor_before_status=$?
set -e
if [ "$doctor_before_status" -eq 0 ]; then
	echo "unprofiled cpak passed doctor before AppArmor setup" >&2
	exit 1
fi
python3 - "$work/doctor-before-apparmor.json" <<'PY'
import json
import pathlib
import sys

report = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
overlay = next(check for check in report["checks"] if check["name"] == "rootless OverlayFS")
if overlay["available"]:
    raise SystemExit("unprofiled cpak mounted OverlayFS before AppArmor setup")
if "cpak system setup" not in overlay["detail"]:
    raise SystemExit("doctor did not explain how to install the AppArmor profile")
PY
sudo "$cpak" system setup
mkdir -p "$work/cli" "$work/helpers"
cp "$root/out/cpak" "$work/cli/cpak"
cp "$root/out/cpak-storaged" "$work/helpers/cpak-storaged"
chmod 0755 "$work/cli/cpak" "$work/helpers/cpak-storaged"
cat >"$work/helpers/xdg-open" <<'EOF'
#!/bin/sh
case "${1:-}" in
	http://*|https://*|mailto:*) exec /usr/bin/xdg-open "$@" ;;
esac
printf '%s\n' "${1:-}" >>"$CPAK_INTEGRATION_OPEN_LOG"
EOF
chmod 0755 "$work/helpers/xdg-open"
cat >"$work/helpers/gio" <<'EOF'
#!/bin/sh
if [ "$#" -eq 2 ] && [ "$1" = open ]; then
	case "$2" in
		http://*|https://*|mailto:*) exec /usr/bin/gio "$@" 2>>"$CPAK_INTEGRATION_OPEN_LOG.stderr.log" ;;
		*) printf '%s\n' "$2" >>"$CPAK_INTEGRATION_OPEN_LOG"; exit 0 ;;
	esac
fi
exec /usr/bin/gio "$@"
EOF
chmod 0755 "$work/helpers/gio"
export CPAK_INTEGRATION_OPEN_LOG="$work/open-local-paths.log"
PATH="$work/helpers:$PATH"
export PATH
cpak="$work/cli/cpak"
sudo grep -Fx 'cpak-userns (unconfined)' /sys/kernel/security/apparmor/profiles >/dev/null
pkaction --action-id it.cpak.system.enrol-anchor >/dev/null
for iteration in 1 2 3; do
	"$cpak" doctor --json >"$work/doctor-after-apparmor-$iteration.json"
	python3 - "$work/doctor-after-apparmor-$iteration.json" <<'PY'
import json
import pathlib
import sys

report = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
overlay = next(check for check in report["checks"] if check["name"] == "rootless OverlayFS")
if not report["ready"] or not overlay["available"]:
    raise SystemExit("profiled cpak did not pass its runtime checks")
PY
done
if [ "$(cat "$restriction")" != 1 ]; then
	echo "cpak disabled Ubuntu's AppArmor user namespace restriction" >&2
	exit 1
fi
if "$root/out/cpak-integration-probe" nested-mount >"$work/unprofiled-userns.log" 2>&1; then
	echo "unprofiled process mounted inside a user namespace" >&2
	exit 1
fi
echo "AppArmor user namespace integration passed"
"$root/out/cpak-integration-probe" user-manager-mock "$WAYLAND_DISPLAY" >"$work/user-manager.log" 2>&1 &
service_pids="$service_pids $!"
for attempt in $(seq 1 100); do
	if dbus-send --session --dest=org.freedesktop.DBus --type=method_call --print-reply \
		/org/freedesktop/DBus org.freedesktop.DBus.NameHasOwner \
		string:org.freedesktop.systemd1 | grep -q true; then
		break
	fi
	if [ "$attempt" -eq 100 ]; then
		echo "user manager fixture did not become ready" >&2
		exit 1
	fi
	sleep 0.05
done
WAYLAND_DISPLAY="$stale_wayland_display" "$cpak" service >"$work/cpak-service.log" 2>&1 &
service_pids="$service_pids $!"
mkdir -p "$work/init"
(
	cd "$work/init"
	"$cpak" init --name integration --package-version 1.0.0 --description integration --image example.invalid/integration@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --binary /usr/local/bin/cpak-integration-probe
)
grep -F '"version": "1.0.0"' "$work/init/cpak.json" >/dev/null
install() {
	"$cpak" install --yes "$1"
	installed_origins="${installed_origins:-} $1"
}
run_command() {
	origin=$1
	shift
	"$cpak" run "$origin" -- /usr/local/bin/cpak-integration-probe "$@"
}
run_probe() {
	origin=$1
	shift
	run_command "$origin" "$@"
	"$cpak" stop "$origin"
}

check_application_namespace() {
	origin=$1
	run_command "$origin" application-namespace >/dev/null
	first=$(run_command "$origin" application-namespace | sed -n 's/^application-userns=//p')
	second=$(run_command "$origin" application-namespace | sed -n 's/^application-userns=//p')
	if [ -z "$first" ] || [ "$first" != "$second" ]; then
		echo "application launches did not share their isolated user namespace" >&2
		exit 1
	fi
}

wait_browser_url() {
	origin=$1
	url=$2
	for attempt in $(seq 1 100); do
		browser_state=$(run_command "$origin" browser-read 2>/dev/null || true)
		if printf '%s\n' "$browser_state" | grep -F "$url" >/dev/null; then
			return 0
		fi
		sleep 0.05
	done
	echo "browser did not receive $url" >&2
	return 1
}

slirp_pid() {
	pgrep -n -x slirp4netns 2>/dev/null || true
}

replace_host_file() {
	sudo cp -P "$1" "$2.cpak-new"
	sudo mv -T "$2.cpak-new" "$2"
}

restore_host_files() {
	replace_host_file "$work/resolv.conf.saved" /etc/resolv.conf
	replace_host_file "$work/hosts.saved" /etc/hosts
	host_files_replaced=false
}

wait_host_configuration() {
	expected_start=$1
	expected=$2
	for attempt in $(seq 1 300); do
		current=$(run_command "$manifest_host/integration/loopback" host-configuration 2>/dev/null || true)
		if [ "$(printf '%s\n' "$current" | sed -n 1p)" != "$expected_start" ]; then
			echo "the host-network instance restarted instead of following the host" >&2
			exit 1
		fi
		if printf '%s\n' "$current" | grep -Fx -- "$expected" >/dev/null; then
			return 0
		fi
		sleep 0.05
	done
	printf '%s\n' "$current" >&2
	echo "the host-network instance did not follow: $expected" >&2
	exit 1
}

network_supervisor_pid() {
	ps -eo pid=,args= | awk '$0 ~ /cpak [n]etwork-helper/ {print $1}' | tail -n 1
}

wait_no_slirp() {
	for attempt in $(seq 1 100); do
		if [ -z "$(slirp_pid)" ]; then
			return 0
		fi
		sleep 0.05
	done
	echo "slirp4netns did not stop" >&2
	return 1
}

private_origin=github.com/integration/private
install "$private_origin"
run_probe "$private_origin" private

desktop_origin="$manifest_host/integration/desktop"
install "$desktop_origin"
run_command "$desktop_origin" desktop
for attempt in $(seq 1 32); do
	run_command "$desktop_origin" seccomp >/dev/null
done
"$cpak" stop "$desktop_origin"
echo "thread-pinned seccomp probe passed"

guest_origin="$manifest_host/integration/guest-environment"
LANG=en_US.UTF-8 LC_ALL= LC_NUMERIC=ru_RU.UTF-8 XDG_DATA_DIRS=/nix/store/desktop/share:/run/current-system/sw/share install "$guest_origin"
LANG=en_US.UTF-8 LC_ALL= LC_NUMERIC=ru_RU.UTF-8 XDG_DATA_DIRS=/nix/store/desktop/share:/run/current-system/sw/share run_probe "$guest_origin" guest-environment

install "$manifest_host/integration/session-bus"
run_probe "$manifest_host/integration/session-bus" session-bus-own

install "$manifest_host/integration/nested-sandbox"
check_application_namespace "$manifest_host/integration/nested-sandbox"
run_probe "$manifest_host/integration/nested-sandbox" nested-mount
install "$manifest_host/integration/nested-sandbox-disabled"
check_application_namespace "$manifest_host/integration/nested-sandbox-disabled"

working_origin="$manifest_host/integration/working-directory"
shared_directory="$HOME/cpak-working-directory"
mkdir -p "$shared_directory/first" "$shared_directory/second"
install "$working_origin"
first=$(cd "$shared_directory/first" && run_command "$working_origin" working-directory)
printf '%s\n' "$first" | grep -Fx "working-directory=$shared_directory/first"
second=$("$cpak" run --working-directory "$shared_directory/second" "$working_origin" -- /usr/local/bin/cpak-integration-probe working-directory)
printf '%s\n' "$second" | grep -Fx "working-directory=$shared_directory/second"
first_namespace=$(printf '%s\n' "$first" | sed -n 's/^application-userns=//p')
second_namespace=$(printf '%s\n' "$second" | sed -n 's/^application-userns=//p')
if [ -z "$first_namespace" ] || [ "$first_namespace" != "$second_namespace" ]; then
	echo "working-directory probe did not reuse the application namespace" >&2
	exit 1
fi
if "$cpak" run --working-directory "$HOME" "$working_origin" -- /usr/local/bin/cpak-integration-probe working-directory >"$work/unshared-working-directory.log" 2>&1; then
	echo "run accepted a directory outside the package grants" >&2
	exit 1
fi
grep -F 'working directory is not shared with this application' "$work/unshared-working-directory.log"
"$cpak" stop "$working_origin"
run_probe "$manifest_host/integration/nested-sandbox-disabled" blocked-mount

browser_origin="$manifest_host/integration/browser"
uri_origin="$manifest_host/integration/uri"
install "$browser_origin"
install "$uri_origin"
desktop_file="$HOME/.local/share/applications/cpak-integration-browser.desktop"
if [ ! -f "$desktop_file" ]; then
	echo "browser desktop entry was not exported" >&2
	exit 1
fi
update-desktop-database "$HOME/.local/share/applications"
xdg-mime default cpak-integration-browser.desktop x-scheme-handler/http
xdg-mime default cpak-integration-browser.desktop x-scheme-handler/https
if [ "$(xdg-mime query default x-scheme-handler/https)" != "cpak-integration-browser.desktop" ]; then
	echo "browser desktop entry is not the HTTPS handler" >&2
	exit 1
fi
run_command "$browser_origin" browser-server >"$work/browser-container.log" 2>&1 &
browser_client_pid=$!
for attempt in $(seq 1 600); do
	browser_marker=$(sed -n 's/^server=//p' "$work/browser-container.log" | head -n 1)
	if [ -n "$browser_marker" ]; then
		break
	fi
	if ! kill -0 "$browser_client_pid" 2>/dev/null; then
		echo "browser fixture exited before readiness" >&2
		exit 1
	fi
	if [ "$attempt" -eq 600 ]; then
		echo "browser fixture did not become ready" >&2
		exit 1
	fi
	sleep 0.05
done
policy_marker="$work/uri-policy-marker"
touch "$policy_marker"
WAYLAND_DISPLAY="$stale_wayland_display" run_command "$uri_origin" desktop
uri_policy_count=$(find "$broker_runtime/policies" -type f -newer "$policy_marker" | wc -l)
if [ "$uri_policy_count" -ne 1 ]; then
	echo "URI container created $uri_policy_count broker policies, want one" >&2
	exit 1
fi
uri_policy=$(find "$broker_runtime/policies" -type f -newer "$policy_marker")
if grep -F '"desktop_environment"' "$uri_policy" >/dev/null; then
	echo "new broker policy persisted its container display" >&2
	exit 1
fi
sed 's/^{/{"desktop_environment":["WAYLAND_DISPLAY=wayland-cpak-stale"],/' "$uri_policy" >"$uri_policy.tmp"
chmod 0600 "$uri_policy.tmp"
mv "$uri_policy.tmp" "$uri_policy"
legacy_url="https://example.com/cpak-legacy-display"
legacy_client_log="$work/legacy-uri.log"
WAYLAND_DISPLAY="$stale_wayland_display" timeout -k 5s 15s "$cpak" run "$uri_origin" @/usr/local/bin/xdg-open -- "$legacy_url" >"$legacy_client_log" 2>&1 &
uri_client_pid=$!
for attempt in $(seq 1 400); do
	browser_process_state=$(awk '{print $3}' "/proc/$browser_client_pid/stat" 2>/dev/null || true)
	if [ -z "$browser_process_state" ] || [ "$browser_process_state" = Z ]; then
		cat "$legacy_client_log" >&2
		echo "legacy URI policy replaced the running browser container" >&2
		exit 1
	fi
	uri_process_state=$(awk '{print $3}' "/proc/$uri_client_pid/stat" 2>/dev/null || true)
	if [ -z "$uri_process_state" ] || [ "$uri_process_state" = Z ]; then
		if ! wait "$uri_client_pid"; then
			cat "$legacy_client_log" >&2
			echo "legacy URI handoff did not return" >&2
			exit 1
		fi
		uri_client_pid=
		break
	fi
	if [ "$attempt" -eq 400 ]; then
		cat "$legacy_client_log" >&2
		echo "legacy URI handoff did not return" >&2
		exit 1
	fi
	sleep 0.05
done
for attempt in $(seq 1 40); do
	browser_process_state=$(awk '{print $3}' "/proc/$browser_client_pid/stat" 2>/dev/null || true)
	if [ -z "$browser_process_state" ] || [ "$browser_process_state" = Z ]; then
		cat "$legacy_client_log" >&2
		echo "legacy URI policy replaced the running browser container" >&2
		exit 1
	fi
	sleep 0.05
done
wait_browser_url "$browser_origin" "$legacy_url"
legacy_browser_state=$(run_command "$browser_origin" browser-read)
if [ "$(printf '%s\n' "$legacy_browser_state" | sed -n 's/^server=//p' | head -n 1)" != "$browser_marker" ]; then
	echo "legacy URI policy replaced the running browser container" >&2
	exit 1
fi
xdg_url="https://example.com/cpak-xdg-open"
gio_url="https://example.com/cpak-gio-open"
warm_url="https://example.com/cpak-xdg-open-warm"
"$cpak" inspect "$uri_origin" >"$work/uri-before-display-change.json"
if run_command "$uri_origin" open-local-file >"$work/uri-display-change.log" 2>&1; then
	echo "display change replaced a running URI container" >&2
	exit 1
fi
grep -F 'is still running but cannot be reused' "$work/uri-display-change.log" >/dev/null
"$cpak" inspect "$uri_origin" >"$work/uri-after-display-change.json"
python3 - "$work/uri-before-display-change.json" "$work/uri-after-display-change.json" <<'PY'
import json
import os
import sys

before, after = [json.load(open(path, encoding="utf-8")) for path in sys.argv[1:]]
if not isinstance(before, dict) or not isinstance(after, dict):
    raise SystemExit("display change lost the URI container")
for key in ("container_id", "container_pid"):
    if before[key] != after[key]:
        raise SystemExit("display change replaced the URI container")
os.kill(after["container_pid"], 0)
PY
"$cpak" stop "$uri_origin"
run_command "$uri_origin" open-local-file
run_command "$uri_origin" gio-open-local-file
run_command "$uri_origin" open-local-folder
uri_private_home=$(python3 - "$broker_runtime/policies" "$HOME" <<'PY'
import json
import pathlib
import sys

directory = pathlib.Path(sys.argv[1])
home = sys.argv[2]
matches = []
for path in directory.iterdir():
    policy = json.loads(path.read_text(encoding="utf-8"))
    if not policy.get("allow_open_uri"):
        continue
    for grant in policy.get("open_uri_paths", []):
        if grant.get("target") == home:
            matches.append(grant["source"])
if len(matches) != 1:
    raise SystemExit(f"expected one URI private home mapping, found {len(matches)}")
print(matches[0])
PY
)
expected_file="$uri_private_home/Downloads/cpak-open-local-file.txt"
for attempt in $(seq 1 100); do
	if [ -f "$CPAK_INTEGRATION_OPEN_LOG" ] && [ "$(wc -l <"$CPAK_INTEGRATION_OPEN_LOG")" -eq 3 ]; then
		break
	fi
	if [ "$attempt" -eq 100 ]; then
		echo "local file handoff did not reach the host backend" >&2
		exit 1
	fi
	sleep 0.05
done
printf '%s\n%s\n%s\n' "$expected_file" "$expected_file" "$uri_private_home/Downloads" >"$work/expected-open-local-paths.log"
sort "$work/expected-open-local-paths.log" >"$work/expected-open-local-paths.sorted"
sort "$CPAK_INTEGRATION_OPEN_LOG" >"$work/open-local-paths.sorted"
if ! cmp "$work/expected-open-local-paths.sorted" "$work/open-local-paths.sorted"; then
	echo "local file handoff used the wrong host paths" >&2
	exit 1
fi
if ! timeout -k 5s 15s "$cpak" run "$uri_origin" @/usr/local/bin/xdg-open -- "$xdg_url"; then
	echo "xdg-open URI handoff did not return" >&2
	exit 1
fi
wait_browser_url "$browser_origin" "$xdg_url"
if ! timeout -k 5s 15s "$cpak" run "$uri_origin" @/usr/local/bin/gio -- open "$gio_url"; then
	echo "gio URI handoff did not return" >&2
	exit 1
fi
wait_browser_url "$browser_origin" "$gio_url"
if ! timeout -k 5s 15s "$cpak" run "$uri_origin" @/usr/local/bin/xdg-open -- "$warm_url"; then
	echo "warm URI handoff did not return" >&2
	exit 1
fi
wait_browser_url "$browser_origin" "$warm_url"
browser_state=$(run_command "$browser_origin" browser-read)
if [ "$(printf '%s\n' "$browser_state" | sed -n 's/^server=//p' | head -n 1)" != "$browser_marker" ]; then
	echo "URI handoff replaced the running browser container" >&2
	exit 1
fi
echo "URI handoff probe passed"
"$cpak" stop "$uri_origin"
"$cpak" stop "$browser_origin"
wait "$browser_client_pid" 2>/dev/null || true
browser_client_pid=

install "$manifest_host/integration/bluetooth"
run_probe "$manifest_host/integration/bluetooth" bluetooth
wait_no_slirp

install "$manifest_host/integration/loopback"
run_probe "$manifest_host/integration/loopback" loopback

host_interface=$(ip -4 route show default | awk 'NR == 1 {print $5}')
if [ -z "$host_interface" ]; then
	echo "host network interface is unavailable" >&2
	exit 1
fi
network_fixture_ip=192.0.2.1
sudo ip address add "$network_fixture_ip/32" dev "$host_interface"
network_origin="$manifest_host/integration/network"
network_url="http://$network_fixture_ip:18080/ready"
install "$network_origin"
path_without_slirp="$work/path-without-slirp"
mkdir -p "$path_without_slirp"
for directory in /usr/local/bin /usr/bin /bin /usr/sbin /sbin; do
	for candidate in "$directory"/*; do
		[ -x "$candidate" ] || continue
		name=${candidate##*/}
		[ "$name" = slirp4netns ] && continue
		[ -e "$path_without_slirp/$name" ] || ln -s "$candidate" "$path_without_slirp/$name"
	done
done
if ! PATH="$path_without_slirp" "$cpak" run "$network_origin" -- /usr/local/bin/cpak-integration-probe network "$network_url" >"$work/network-bootstrap.log" 2>&1; then
	cat "$work/network-bootstrap.log" >&2
	echo "network helper bootstrap failed without a host slirp4netns" >&2
	exit 1
fi
downloaded_slirp=$(find "$CPAK_INSTALLATION_PATH/cache/network" -type f -name slirp4netns -perm -u+x -print -quit)
if [ -z "$downloaded_slirp" ]; then
	echo "verified network helper was not cached" >&2
	exit 1
fi
printf '%s  %s\n' '8e54132bc80fc60d53af4b544dae63a81151774b56f129e572f7f1a2e89a57cf' "$downloaded_slirp" | sha256sum --check --status
echo "network helper bootstrap probe passed"
printf 'nameserver 192.0.2.254\n' >"$work/resolver-old"
printf 'nameserver 127.0.0.1\n' >"$work/resolver-new"
sudo dnsmasq --keep-in-foreground --no-resolv --no-hosts --bind-interfaces \
	--listen-address=127.0.0.1 --address="/cpak-switch.test/$network_fixture_ip" >"$work/dns.log" 2>&1 &
dns_pid=$!
service_pids="$service_pids $dns_pid"
for attempt in $(seq 1 100); do
	if sudo ss -lunp | grep -F '127.0.0.1:53' >/dev/null; then
		break
	fi
	if [ "$attempt" -eq 100 ]; then
		echo "DNS fixture did not become ready" >&2
		exit 1
	fi
	sleep 0.05
done
host_follow_start=$(run_command "$manifest_host/integration/loopback" host-configuration | sed -n 1p)
sudo cp -P /etc/resolv.conf "$work/resolv.conf.saved"
sudo cp -P /etc/hosts "$work/hosts.saved"
host_files_replaced=true
replace_host_file "$work/resolver-old" /etc/resolv.conf
wait_host_configuration "$host_follow_start" "nameserver 192.0.2.254"
replace_host_file "$work/resolver-new" /etc/resolv.conf
wait_host_configuration "$host_follow_start" "nameserver 127.0.0.1"
{ cat /etc/hosts; printf '192.0.2.77 cpak-follow.test\n'; } >"$work/hosts-new"
replace_host_file "$work/hosts-new" /etc/hosts
wait_host_configuration "$host_follow_start" "192.0.2.77 cpak-follow.test"
restore_host_files
sudo mount --bind "$work/resolver-old" /etc/resolv.conf
resolver_mount_active=true
run_command "$network_origin" network-slow "$network_url" >"$work/network-concurrent-1.log" 2>&1 &
network_client_1=$!
run_command "$network_origin" network-slow "$network_url" >"$work/network-concurrent-2.log" 2>&1 &
network_client_2=$!
if ! wait "$network_client_1"; then
	cat "$work/network-concurrent-1.log" >&2
	echo "first concurrent invocation failed" >&2
	exit 1
fi
if ! wait "$network_client_2"; then
	cat "$work/network-concurrent-2.log" >&2
	echo "second concurrent invocation failed" >&2
	exit 1
fi
run_command "$network_origin" network "$network_url"
network_helper=$(slirp_pid)
if [ -z "$network_helper" ] || ! kill -0 "$network_helper" 2>/dev/null; then
	echo "isolated network helper is not alive" >&2
	exit 1
fi
network_supervisor=$(network_supervisor_pid)
if [ -z "$network_supervisor" ] || ! kill -0 "$network_supervisor" 2>/dev/null; then
	echo "network supervisor is not alive" >&2
	exit 1
fi
if run_command "$network_origin" network "http://cpak-switch.test:18080/ready" >/dev/null 2>&1; then
	echo "stale resolver unexpectedly reached the DNS fixture" >&2
	exit 1
fi
sudo umount /etc/resolv.conf
resolver_mount_active=false
sudo mount --bind "$work/resolver-new" /etc/resolv.conf
resolver_mount_active=true
"$cpak" stop "$manifest_host/integration/loopback"
for attempt in $(seq 1 200); do
	refreshed_helper=$(slirp_pid)
	if [ -n "$refreshed_helper" ] && [ "$refreshed_helper" != "$network_helper" ]; then
		break
	fi
	if [ "$attempt" -eq 200 ]; then
		echo "resolver change did not refresh slirp4netns" >&2
		exit 1
	fi
	sleep 0.05
done
if [ "$(network_supervisor_pid)" != "$network_supervisor" ]; then
	echo "resolver refresh replaced the network supervisor" >&2
	exit 1
fi
run_command "$network_origin" network "http://cpak-switch.test:18080/ready"
if run_command "$network_origin" network "http://10.0.2.2:18080/ready" >/dev/null 2>&1; then
	echo "ordinary network access exposed the host gateway" >&2
	exit 1
fi
sudo umount /etc/resolv.conf
resolver_mount_active=false
network_helper=$refreshed_helper
for iteration in 1 2 3; do
	run_command "$network_origin" network "$network_url"
	if [ "$(slirp_pid)" != "$network_helper" ]; then
		echo "warm network invocation replaced its helper" >&2
		exit 1
	fi
done
kill "$network_helper"
for attempt in $(seq 1 100); do
	if ! kill -0 "$network_helper" 2>/dev/null; then
		break
	fi
	sleep 0.05
done
run_command "$network_origin" network "$network_url"
replacement_helper=$(slirp_pid)
if [ -z "$replacement_helper" ] || [ "$replacement_helper" = "$network_helper" ] || ! kill -0 "$replacement_helper" 2>/dev/null; then
	echo "dead network helper did not rebuild the container" >&2
	exit 1
fi
"$cpak" stop "$network_origin" --package-version main
wait_no_slirp

offline_origin="$manifest_host/integration/network-disabled"
install "$offline_origin"
run_command "$offline_origin" network-disabled "$network_url"
if [ -n "$(slirp_pid)" ]; then
	echo "network-disabled package started slirp4netns" >&2
	exit 1
fi
"$cpak" stop "$offline_origin"

install "$manifest_host/integration/environment"
check_application_namespace "$manifest_host/integration/environment"
run_probe "$manifest_host/integration/environment" root-identity
"$cpak" environment create --name system-identities --origin "$manifest_host/integration/environment" --package-version main
"$cpak" environment shell --environment system-identities --command /usr/local/bin/cpak-integration-probe -- persistence-write
"$cpak" environment stop --environment system-identities
"$cpak" environment shell --environment system-identities --command /usr/local/bin/cpak-integration-probe -- persistence-read
"$cpak" environment shell --environment system-identities --command /usr/local/bin/cpak-integration-probe -- system-identities
"$cpak" environment stop --environment system-identities
"$cpak" environment delete --environment system-identities

install "$manifest_host/integration/dependency-main"
run_probe "$manifest_host/integration/dependency-main" dependency

install "$manifest_host/integration/addon"
install "$manifest_host/integration/addon-main"
"$cpak" addon list "$manifest_host/integration/addon-main" --json | grep -F "$manifest_host/integration/addon" >/dev/null
run_probe "$manifest_host/integration/addon-main" addon

echo "cpak integration suite passed"
