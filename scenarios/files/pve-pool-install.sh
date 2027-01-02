#!/usr/bin/env bash
# Install, check or remove the thin-pool space collector on ONE Proxmox host.
# Run from a workstation with root SSH to it.
#
# Usage: pve-pool-install.sh <host-address> check | apply | verify | undo
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
TEXTFILE_DIR=/var/lib/prometheus/node-exporter
LINK=$TEXTFILE_DIR/pve_pool.prom
TARGET=/run/pve-pool/pool.prom

die() { printf 'error: %s\n' "$*" >&2; exit 1; }

[ $# -eq 2 ] || die "usage: $0 <host-address> check | apply | verify | undo"
HOST=$1

remote() { ssh -o BatchMode=yes -o ConnectTimeout=10 "root@$HOST" "$@"; }
put() { remote "install -m $1 /dev/stdin $2" <"$HERE/$3"; }

check() {
  remote "set -e
    hostname
    python3 -V
    command -v lvs
    lvs --reportformat json --units b --nosuffix -o vg_name,lv_name,lv_attr,segtype >/dev/null
    systemctl is-active prometheus-node-exporter
    ls -ld $TEXTFILE_DIR
    ls -l $TEXTFILE_DIR"
}

apply() {
  remote "[ ! -e $LINK ] && [ ! -L $LINK ] || [ \"\$(readlink $LINK)\" = $TARGET ]" ||
    die "$LINK exists and is not ours"
  remote "test -d $TEXTFILE_DIR" || die "$TEXTFILE_DIR is missing; install node-exporter first"

  put 0755 /usr/local/sbin/pve-pool-textfile pve-pool-textfile.py
  put 0644 /etc/systemd/system/pve-pool.service pve-pool.service
  put 0644 /etc/systemd/system/pve-pool.timer pve-pool.timer

  # The link is made only after a good run, so a failure leaves node-exporter alone.
  remote "systemctl daemon-reload && systemctl start pve-pool.service" || {
    remote "journalctl -u pve-pool.service -n 20 --no-pager" || true
    die "the first run failed; run undo"
  }
  remote "set -e
    ln -sfn $TARGET $LINK
    systemctl enable --now pve-pool.timer"
  verify
}

# Read over the LAN address: node-exporter does not listen on loopback.
verify() {
  local metrics
  remote "set -e
    systemctl is-active pve-pool.timer
    cat $TARGET"
  metrics=$(curl -sf --max-time 10 "http://$HOST:9100/metrics") || die "cannot scrape $HOST:9100"
  grep '^pve_pool_' <<<"$metrics" || die "node-exporter does not export the values"
  grep -qx 'node_textfile_scrape_error 0' <<<"$metrics" || die "node_textfile_scrape_error is not 0"
  echo "ok: $HOST"
}

undo() {
  remote "set -e
    if [ -e /etc/systemd/system/pve-pool.timer ]; then systemctl disable --now pve-pool.timer; fi
    [ \"\$(readlink $LINK)\" != $TARGET ] || rm $LINK
    rm -f /etc/systemd/system/pve-pool.timer /etc/systemd/system/pve-pool.service
    rm -f /usr/local/sbin/pve-pool-textfile
    rm -rf /run/pve-pool
    systemctl daemon-reload
    systemctl reset-failed pve-pool.service 2>/dev/null || true"
  echo "removed from $HOST"
}

case $2 in
  check) check ;;
  apply) apply ;;
  verify) verify ;;
  undo) undo ;;
  *) die "unknown action: $2" ;;
esac
