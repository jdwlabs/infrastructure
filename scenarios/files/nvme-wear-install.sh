#!/usr/bin/env bash
# Install, check or remove the NVMe wear collector on ONE Proxmox host.
# Run from a workstation with root SSH to it.
#
# Usage: nvme-wear-install.sh <host-address> check | apply | verify | undo
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
TEXTFILE_DIR=/var/lib/prometheus/node-exporter
LINK=$TEXTFILE_DIR/nvme_wear.prom
TARGET=/run/nvme-wear/nvme.prom

die() { printf 'error: %s\n' "$*" >&2; exit 1; }

[ $# -eq 2 ] || die "usage: $0 <host-address> check | apply | verify | undo"
HOST=$1

remote() { ssh -o BatchMode=yes -o ConnectTimeout=10 "root@$HOST" "$@"; }
put() { remote "install -m $1 /dev/stdin $2" <"$HERE/$3"; }

check() {
  remote "set -e
    hostname
    python3 -V
    smartctl -j --scan | grep -q '\"NVMe\"' && echo 'NVMe drive found'
    systemctl is-active prometheus-node-exporter
    ls -ld $TEXTFILE_DIR
    ls -l $TEXTFILE_DIR"
}

apply() {
  remote "[ ! -e $LINK ] && [ ! -L $LINK ] || [ \"\$(readlink $LINK)\" = $TARGET ]" ||
    die "$LINK exists and is not ours"
  remote "test -d $TEXTFILE_DIR" || die "$TEXTFILE_DIR is missing; install node-exporter first"

  put 0755 /usr/local/sbin/nvme-wear-textfile nvme-wear-textfile.py
  put 0644 /etc/systemd/system/nvme-wear.service nvme-wear.service
  put 0644 /etc/systemd/system/nvme-wear.timer nvme-wear.timer

  # The link is made only after a good run, so a failure leaves node-exporter alone.
  remote "systemctl daemon-reload && systemctl start nvme-wear.service" || {
    remote "journalctl -u nvme-wear.service -n 20 --no-pager" || true
    die "the first run failed; run undo"
  }
  remote "set -e
    ln -sfn $TARGET $LINK
    systemctl enable --now nvme-wear.timer"
  verify
}

# Read over the LAN address: node-exporter does not listen on loopback.
verify() {
  local metrics
  remote "set -e
    systemctl is-active nvme-wear.timer
    cat $TARGET"
  metrics=$(curl -sf --max-time 10 "http://$HOST:9100/metrics") || die "cannot scrape $HOST:9100"
  grep '^nvme_smart_' <<<"$metrics" || die "node-exporter does not export the values"
  grep -qx 'node_textfile_scrape_error 0' <<<"$metrics" || die "node_textfile_scrape_error is not 0"
  echo "ok: $HOST"
}

undo() {
  remote "set -e
    if [ -e /etc/systemd/system/nvme-wear.timer ]; then systemctl disable --now nvme-wear.timer; fi
    [ \"\$(readlink $LINK)\" != $TARGET ] || rm $LINK
    rm -f /etc/systemd/system/nvme-wear.timer /etc/systemd/system/nvme-wear.service
    rm -f /usr/local/sbin/nvme-wear-textfile
    rm -rf /run/nvme-wear
    systemctl daemon-reload
    systemctl reset-failed nvme-wear.service 2>/dev/null || true"
  echo "removed from $HOST"
}

case $2 in
  check) check ;;
  apply) apply ;;
  verify) verify ;;
  undo) undo ;;
  *) die "unknown action: $2" ;;
esac
