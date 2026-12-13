#!/usr/bin/env bash
# LibreArca installer.
#
# Run from the unpacked release folder (next to the librearca and
# librearca-engine binaries):
#
#   sudo ./install.sh                         fresh install
#   sudo ./install.sh --restore FILE          fresh install from a config bundle
#   sudo ./install.sh --restore-from-s3       same, fetching the newest bundle from S3
#   sudo ./install.sh --import TOML [--env F] register an existing Corso repo (read-only archive)
#   sudo ./install.sh --upgrade               replace the binaries, keep everything else
#   sudo ./install.sh --rollback              go back to the previous binaries
#   sudo ./install.sh --uninstall [--purge]   remove (purge also deletes data and keys)
#
# Options: --listen ADDR (default :8443), --yes (no prompts where possible).
set -euo pipefail

APP=librearca
PREFIX=/opt/$APP
BIN=$PREFIX/bin
ETC=/etc/$APP
DATA=/var/lib/$APP
LOGS=/var/log/$APP
UNIT=/etc/systemd/system/$APP.service
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

MODE=install
RESTORE_FILE=""
IMPORT_TOML=""
IMPORT_ENV=""
LISTEN=":8443"
YES=0
PURGE=0

c_bold=$'\e[1m'; c_red=$'\e[31m'; c_grn=$'\e[32m'; c_yel=$'\e[33m'; c_off=$'\e[0m'
[ -t 1 ] || { c_bold=""; c_red=""; c_grn=""; c_yel=""; c_off=""; }
say()  { echo "${c_bold}==>${c_off} $*"; }
ok()   { echo "${c_grn}ok${c_off}  $*"; }
warn() { echo "${c_yel}warning:${c_off} $*" >&2; }
die()  { echo "${c_red}error:${c_off} $*" >&2; exit 1; }

ask() { # ask "question" default -> echoes answer
  local q=$1 def=${2:-} a
  if [ "$YES" = 1 ]; then echo "$def"; return; fi
  read -r -p "$q${def:+ [$def]}: " a </dev/tty
  echo "${a:-$def}"
}

confirm() { # confirm "question" -> 0 if yes
  [ "$YES" = 1 ] && return 0
  local a
  read -r -p "$1 [y/N]: " a </dev/tty
  [[ "$a" =~ ^[Yy] ]]
}

while [ $# -gt 0 ]; do
  case "$1" in
    --restore) MODE=restore; RESTORE_FILE=${2:-}; shift ;;
    --restore-from-s3) MODE=restore-s3 ;;
    --import) MODE=import; IMPORT_TOML=${2:-}; shift ;;
    --env) IMPORT_ENV=${2:-}; shift ;;
    --upgrade) MODE=upgrade ;;
    --rollback) MODE=rollback ;;
    --uninstall) MODE=uninstall ;;
    --purge) PURGE=1 ;;
    --listen) LISTEN=${2:-}; shift ;;
    --yes|-y) YES=1 ;;
    -h|--help) sed -n '2,20p' "$0"; exit 0 ;;
    *) die "unknown option $1 (see --help)" ;;
  esac
  shift
done

[ "$(id -u)" = 0 ] || die "run with sudo"
command -v systemctl >/dev/null || die "systemd is required"

check_os() {
  if [ -r /etc/os-release ]; then
    . /etc/os-release
    case "${ID:-}:${VERSION_ID:-}" in
      ubuntu:26.04|ubuntu:24.04|debian:13|debian:12) ok "$PRETTY_NAME" ;;
      *) warn "tested on Ubuntu 26.04 and 24.04 and Debian 12/13; this is ${PRETTY_NAME:-unknown}. Continuing." ;;
    esac
  fi
  case "$(uname -m)" in
    x86_64|aarch64) ;;
    *) die "unsupported CPU $(uname -m)" ;;
  esac
  local mem_kb
  mem_kb=$(awk '/MemTotal/ {print $2}' /proc/meminfo)
  if [ "${mem_kb:-0}" -lt 3800000 ]; then
    warn "less than 4 GB of RAM. Large mailboxes and OneDrives need 4 to 8 GB."
  fi
}

need_binaries() {
  for b in $APP $APP-engine; do
    [ -x "$HERE/$b" ] || die "$HERE/$b not found: run install.sh from the unpacked release folder"
  done
}

create_user() {
  if ! id $APP >/dev/null 2>&1; then
    useradd --system --home-dir "$DATA" --shell /usr/sbin/nologin --user-group $APP
    ok "created system user $APP"
  fi
}

make_dirs() {
  install -d -m 0755 "$PREFIX" "$BIN"
  install -d -m 0750 -o $APP -g $APP "$ETC" "$DATA" "$LOGS"
}

install_binaries() {
  for b in $APP $APP-engine; do
    if [ -f "$BIN/$b" ]; then cp -p "$BIN/$b" "$BIN/$b.prev"; fi
    install -m 0755 "$HERE/$b" "$BIN/$b.new"
    mv -f "$BIN/$b.new" "$BIN/$b"
  done
  ln -sf "$BIN/$APP" /usr/local/bin/$APP
  ok "installed $("$BIN/$APP" version) to $BIN"
}

install_system_files() {
  install -m 0644 "$HERE/deploy/$APP.service" "$UNIT"
  [ -d /etc/logrotate.d ] && install -m 0644 "$HERE/deploy/$APP.logrotate" /etc/logrotate.d/$APP
  if [ ! -f "$ETC/$APP.env" ]; then
    cat >"$ETC/$APP.env" <<EOF
# LibreArca server settings. Edit in the GUI (Settings, Server) or here,
# then restart: sudo systemctl restart $APP
LIBREARCA_LISTEN=$LISTEN
LIBREARCA_TLS=self-signed
LIBREARCA_TLS_CERT=
LIBREARCA_TLS_KEY=
EOF
    chown $APP:$APP "$ETC/$APP.env"
    chmod 0640 "$ETC/$APP.env"
  fi
  systemctl daemon-reload
}

fix_owner() { chown -R $APP:$APP "$ETC" "$DATA" "$LOGS"; }

as_app() { runuser -u $APP -- env LIBREARCA_DATA_DIR="$DATA" LIBREARCA_ETC_DIR="$ETC" LIBREARCA_LOG_DIR="$LOGS" "$@"; }

wait_healthy() {
  local port scheme
  port=$(grep -E '^LIBREARCA_LISTEN=' "$ETC/$APP.env" | sed 's/.*://')
  scheme=https
  grep -qE '^LIBREARCA_TLS=off' "$ETC/$APP.env" && scheme=http
  for _ in $(seq 1 30); do
    if curl -fsk "$scheme://127.0.0.1:${port:-8443}/healthz" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  return 1
}

show_access() {
  local port ip scheme=https
  port=$(grep -E '^LIBREARCA_LISTEN=' "$ETC/$APP.env" | sed 's/.*://')
  grep -qE '^LIBREARCA_TLS=off' "$ETC/$APP.env" && scheme=http
  ip=$(hostname -I 2>/dev/null | awk '{print $1}')
  echo
  echo "${c_bold}LibreArca is running.${c_off}"
  echo "  Open:  $scheme://${ip:-this-server}:${port:-8443}/"
  [ "$scheme" = https ] && echo "         (self-signed certificate: your browser will warn the first time)"
  if [ -f "$DATA/setup-token" ]; then
    echo "  Setup token: ${c_bold}$(cat "$DATA/setup-token")${c_off}"
    echo "  (show it again with: sudo $APP setup-token)"
  fi
  if command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q "Status: active"; then
    echo "  The firewall is on. Allow the GUI with: sudo ufw allow ${port:-8443}/tcp"
  fi
  echo
}

start_service() {
  systemctl enable --now $APP >/dev/null
  if wait_healthy; then ok "service started"; else
    journalctl -u $APP -n 30 --no-pager || true
    die "the service did not come up; see the log above"
  fi
}

base_install() {
  check_os
  need_binaries
  command -v curl >/dev/null || { say "installing curl"; apt-get update -qq && apt-get install -y -qq curl ca-certificates; }
  create_user
  make_dirs
  install_binaries
  install_system_files
}

case "$MODE" in
  install)
    if [ -f "$DATA/$APP.db" ]; then
      die "LibreArca is already installed here. Use --upgrade, or --uninstall --purge first."
    fi
    say "Installing LibreArca"
    base_install
    fix_owner
    start_service
    sleep 1
    show_access
    ;;

  restore|restore-s3)
    if [ -f "$DATA/$APP.db" ] && ! confirm "This server already has a LibreArca database. Replace it (the old one is kept as .before-restore)?"; then
      exit 1
    fi
    say "Installing LibreArca from a config backup"
    base_install
    systemctl stop $APP 2>/dev/null || true

    if [ "$MODE" = restore-s3 ]; then
      ep=$(ask "S3 endpoint (host:port, empty for AWS)" "")
      bucket=$(ask "Bucket" "")
      region=$(ask "Region (Garage usually: garage)" "")
      read -r -p "Access key: " AWS_ACCESS_KEY_ID </dev/tty
      read -r -s -p "Secret key: " AWS_SECRET_ACCESS_KEY </dev/tty; echo
      export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
      extra=()
      confirm "Does the endpoint use plain HTTP?" && extra+=(--disable-tls)
      [ "${#extra[@]}" = 0 ] && confirm "Does it use a self-signed certificate?" && extra+=(--skip-verify)
      RESTORE_FILE=$(mktemp /tmp/$APP-XXXX.bundle)
      say "Bundles in that bucket:"
      "$BIN/$APP" fetch-bundle --endpoint "$ep" --bucket "$bucket" --region "$region" "${extra[@]}" --list
      name=$(ask "Bundle to restore (empty for the newest)" "")
      "$BIN/$APP" fetch-bundle --endpoint "$ep" --bucket "$bucket" --region "$region" "${extra[@]}" ${name:+--name "$name"} --out "$RESTORE_FILE" >/dev/null
      unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
    fi

    [ -f "$RESTORE_FILE" ] || die "bundle file $RESTORE_FILE not found"
    "$BIN/$APP" bundle-info "$RESTORE_FILE"
    LIBREARCA_DATA_DIR="$DATA" LIBREARCA_ETC_DIR="$ETC" LIBREARCA_LOG_DIR="$LOGS" \
      "$BIN/$APP" restore-bundle "$RESTORE_FILE"
    [ "$MODE" = restore-s3 ] && rm -f "$RESTORE_FILE"
    fix_owner
    start_service
    show_access
    echo "Sign in with your existing account, check the Review page, and click ${c_bold}Enable${c_off}."
    echo "Stop the old server first so both don't run backups against the same repository."
    ;;

  import)
    [ -f "$IMPORT_TOML" ] || die "usage: --import /path/to/.corso.toml [--env FILE]"
    [ -f "$DATA/$APP.db" ] || { say "Installing LibreArca first"; base_install; fix_owner; start_service; }
    install -m 0640 -o $APP -g $APP "$IMPORT_TOML" "$DATA/import.corso.toml"
    args=(--toml "$DATA/import.corso.toml" --name "$(ask "Name for the old repository" "Corso archive")")
    if [ -n "$IMPORT_ENV" ]; then
      install -m 0600 -o $APP -g $APP "$IMPORT_ENV" "$DATA/import.env"
      args+=(--env "$DATA/import.env")
    fi
    systemctl stop $APP
    as_app "$BIN/$APP" import-corso "${args[@]}"
    rm -f "$DATA/import.corso.toml" "$DATA/import.env"
    start_service
    show_access
    ;;

  upgrade)
    [ -x "$BIN/$APP" ] || die "LibreArca is not installed; run without --upgrade"
    need_binaries
    say "Upgrading $("$BIN/$APP" version) to $("$HERE/$APP" version)"
    systemctl stop $APP
    install_binaries
    install_system_files
    fix_owner
    if systemctl start $APP && wait_healthy; then
      ok "upgraded"
    else
      warn "the new version did not start; rolling back"
      for b in $APP $APP-engine; do [ -f "$BIN/$b.prev" ] && mv -f "$BIN/$b.prev" "$BIN/$b"; done
      systemctl restart $APP
      wait_healthy && die "rolled back to $("$BIN/$APP" version)" || die "rollback did not start either: journalctl -u $APP"
    fi
    ;;

  rollback)
    for b in $APP $APP-engine; do [ -f "$BIN/$b.prev" ] || die "no previous version to roll back to"; done
    systemctl stop $APP
    for b in $APP $APP-engine; do
      mv -f "$BIN/$b" "$BIN/$b.rolledback"
      mv -f "$BIN/$b.prev" "$BIN/$b"
    done
    start_service
    ok "now running $("$BIN/$APP" version)"
    warn "if the newer version changed the database, restore the config bundle it made before upgrading"
    ;;

  uninstall)
    if [ "$PURGE" = 1 ]; then
      echo "${c_red}This deletes the database, master key, logs and settings in $ETC, $DATA and $LOGS.${c_off}"
      echo "Backups in your repositories are not touched, but without a config bundle and the repository password you can't reach them from a new server."
      confirm "Delete everything?" || exit 1
    fi
    systemctl disable --now $APP 2>/dev/null || true
    rm -f "$UNIT" /etc/logrotate.d/$APP /usr/local/bin/$APP
    systemctl daemon-reload
    rm -rf "$PREFIX"
    if [ "$PURGE" = 1 ]; then
      rm -rf "$ETC" "$DATA" "$LOGS"
      userdel $APP 2>/dev/null || true
      ok "removed LibreArca and all its data"
    else
      ok "removed LibreArca; data kept in $ETC, $DATA and $LOGS"
    fi
    ;;
esac
