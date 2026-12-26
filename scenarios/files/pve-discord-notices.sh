#!/usr/bin/env bash
# Add, test, show or remove the Proxmox notification target that posts every host's
# problem notices to Discord.
# Run from a workstation with root SSH to one cluster host. The configuration lives
# in /etc/pve, so it applies to every host in the cluster.
#
# Usage: pve-discord-notices.sh check | apply [--url-file FILE] | test |
#        mail-off | mail-on | undo
# PVE_HOST overrides the host to connect to.
set -euo pipefail

HOST=${PVE_HOST:-192.168.1.200}
TARGET=discord-webhook
MATCHER=discord-problems

die() { printf 'error: %s\n' "$*" >&2; exit 1; }

remote() { ssh -o BatchMode=yes -o ConnectTimeout=10 "root@$HOST" "$@"; }

# Proxmox errors can quote a request URL or a parameter, either of which holds the token.
redact() { sed -E 's#(api/webhooks/)[^ "'\'']+#\1<redacted>#g; s#[A-Za-z0-9_+=/-]{40,}#<redacted>#g'; }

show() {
  remote "pvesh get /cluster/notifications/targets --output-format json; echo
          pvesh get /cluster/notifications/matchers --output-format json; echo" | redact
}

# The token reaches the host on stdin and is added to the arguments inside the
# perl process, so it never shows in a process list or a shell history.
read -r -d '' CREATE_PL <<'PL' || true
use strict;
use warnings;
use MIME::Base64 qw(encode_base64);
my ($name, $boundary, $body) = @ARGV;
my $token = <STDIN> // '';
chomp $token;
die "no token on stdin\n" unless $token =~ m{^\d+/[\w-]+$};
@ARGV = (
    'create', '/cluster/notifications/endpoints/webhook',
    '--name', $name,
    '--method', 'post',
    '--url', 'https://discord.com/api/webhooks/{{ secrets.token }}',
    '--header', 'name=Content-Type,value=' . encode_base64("multipart/form-data; boundary=$boundary", ''),
    '--body', $body,
    '--secret', 'name=token,value=' . encode_base64($token, ''),
    '--comment', 'Problem notices to Discord',
);
# pvesh reads @ARGV while it loads, so it must not be loaded before the line above.
require PVE::CLI::pvesh;
PVE::CLI::pvesh->run_cli_handler();
PL

# The notice text is sent as a file: Discord rejects message content over 2000
# characters, and backup logs and SMART reports can be longer. The title stays in
# the content, so a mail subject over about 1,970 characters is still rejected.
# $1 is the multipart boundary; it is random so no notice text can end a part.
body() {
  printf '%s\r\n' \
    "--$1" \
    'Content-Disposition: form-data; name="payload_json"' \
    'Content-Type: application/json' \
    '' \
    '{"content":"**{{ escape severity }}** {{ fields.hostname }}: {{ escape title }}","allowed_mentions":{"parse":[]}}' \
    "--$1" \
    'Content-Disposition: form-data; name="files[0]"; filename="notice.txt"' \
    'Content-Type: text/plain; charset=utf-8' \
    '' \
    '{{ message }}' \
    "--$1--"
}

apply() {
  local url='' token boundary b64 cmd
  if [ "${1:-}" = --url-file ]; then
    [ -r "${2:-}" ] || die "cannot read the URL file"
    IFS= read -r url < "$2" || [ -n "$url" ] || die "the URL file is empty"
  elif [ $# -eq 0 ]; then
    IFS= read -rsp 'Discord webhook URL (not shown): ' url; echo
  else
    die "unknown argument"
  fi
  url=${url%$'\r'}
  [[ $url =~ ^https://(discord|discordapp)\.com/api/webhooks/([0-9]+/[A-Za-z0-9_-]+)$ ]] ||
    die "that is not a Discord webhook URL"
  token=${BASH_REMATCH[2]}

  if show | grep -qE "\"name\":\"($TARGET|$MATCHER)\""; then
    die "$TARGET or $MATCHER already exists; run undo first"
  fi

  boundary=pvenotice-$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
  b64=$(body "$boundary" | base64 -w0)
  printf -v cmd 'perl -e %q %q %q %q' "$CREATE_PL" "$TARGET" "$boundary" "$b64"
  printf '%s\n' "$token" | remote "$cmd" 2>&1 | redact || die "could not create the target"

  # Added beside default-matcher, so the existing mail target keeps receiving everything.
  remote "pvesh create /cluster/notifications/matchers --name $MATCHER --target $TARGET \
          --match-severity warning,error,unknown --comment 'Problems and root mail to Discord'" ||
    die "target created but matcher failed; run undo"
  show
}

# default-matcher is the only route to the mail-to-root target. $1 is 1 to disable it.
mail_route() { remote "pvesh set /cluster/notifications/matchers/default-matcher --disable $1"; }

undo() {
  local failed=0
  # First, and fatal, so that removing Discord never leaves the cluster with no route at all.
  mail_route 0 || die "mail route not enabled; Discord left in place"
  remote "pvesh delete /cluster/notifications/matchers/$MATCHER" ||
    { echo "matcher not removed" >&2; failed=1; }
  remote "pvesh delete /cluster/notifications/endpoints/webhook/$TARGET" ||
    { echo "target not removed" >&2; failed=1; }
  show || failed=1
  return "$failed"
}

case ${1:-} in
  check)
    remote 'pveversion; curl -s -m 10 -o /dev/null -w "discord https: %{http_code}\n" https://discord.com/api/v10/gateway'
    show
    ;;
  apply) shift; apply "$@" ;;
  test)
    remote "pvesh create /cluster/notifications/targets/$TARGET/test" 2>&1 | redact ||
      die "test failed"
    echo "sent one test notice; confirm it arrived in Discord"
    ;;
  mail-off)
    show | grep -qF "\"name\":\"$MATCHER\"" || die "$MATCHER does not exist; run apply first"
    mail_route 1
    show
    echo "Discord is now the only route; run mail-on if the test notice never arrived"
    ;;
  mail-on) mail_route 0; show ;;
  undo) undo || die "undo is incomplete; see the messages above" ;;
  *) die "usage: $0 check | apply [--url-file FILE] | test | mail-off | mail-on | undo" ;;
esac
