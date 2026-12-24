"""Post corosync membership, quorum and link-down events from the journal to Discord.

Runs on a Proxmox host with the standard library only. See
scenarios/corosync-discord-alert.md.
"""

import json
import os
import queue
import re
import shlex
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

# --boot=all: the events just before a reboot sit in the previous boot.
JOURNALCTL = "journalctl --boot=all --unit=corosync"

MAX_CONTENT = 1900  # Discord rejects content over 2000 characters.
MAX_OUTBOX = 100
MAX_AGE = 24 * 3600

MEMBERSHIP = re.compile(r"A new membership \([^)]*\) was formed\. Members(.*)")
MEMBERS = re.compile(r"\[QUORUM\] Members\[\d+\]: ([\d ]+)")
LINK_DOWN = re.compile(r"host: (\d+) link: (\d+) is down")
LINK_UP = re.compile(r"host: (\d+) link: (\d+) is up")
NO_LINKS = re.compile(r"host: (\d+) has no active links")

OPPOSITE = {
    "joined": "left",
    "left": "joined",
    "quorum-lost": "quorum-regained",
    "quorum-regained": "quorum-lost",
}
UNPOSTED = {
    "joined": "JOINED",
    "left": "LEFT",
    "quorum-lost": "quorum loss",
    "quorum-regained": "quorum regain",
}


def log(text):
    print(text, file=sys.stderr, flush=True)


def clock(stamp):
    return time.strftime("%m-%d %H:%M:%SZ", time.gmtime(stamp))


def classify(message):
    """Return a list of (kind, node, link) for one corosync log line."""
    found = MEMBERSHIP.search(message)
    if found:
        events = []
        for kind in ("joined", "left"):
            ids = re.search(kind + r":((?: \d+)+)", found.group(1))
            if ids:
                events += [(kind, node, None) for node in ids.group(1).split()]
        return events
    if "within the non-primary component" in message:
        return [("quorum-lost", "self", None)]
    if "within the primary component" in message:
        return [("quorum-regained", "self", None)]
    for kind, pattern in (
        ("link-down", LINK_DOWN),
        ("link-up", LINK_UP),
        ("no-links", NO_LINKS),
    ):
        found = pattern.search(message)
        if found:
            link = found.group(2) if pattern.groups == 2 else "all"
            return [(kind, found.group(1), link)]
    if "Corosync Cluster Engine" in message and "starting" in message:
        return [("engine-start", "self", None)]
    return []


class Alerts:
    """Rate limiting and aggregation. All state is JSON-serialisable.

    Each (class, node) posts at most once per window. Everything seen during a
    window is counted and posted when the window closes.
    """

    def __init__(self, state, host, config):
        self.state = state
        self.host = host
        self.config = config
        for name in ("pending", "sent", "down"):
            state.setdefault(name, {})
        state.setdefault("members", "")
        # A restart must not count the time it was stopped as time spent down:
        # the matching "is up" or opposite line may still be waiting to be replayed.
        for entry in [*state["down"].values(), *state["pending"].values()]:
            entry["since"] = time.time()

    def window(self, kind):
        return self.config["link_window" if kind == "link-down" else "window"]

    def cooling(self, key, kind, now):
        sent = self.state["sent"].get(key)
        if sent is not None and sent > now:
            sent = self.state["sent"][key] = now
        return sent is not None and now - sent < self.window(kind)

    def entry(self, key, stamp, now):
        return self.state["pending"].setdefault(
            key,
            {
                "n": 0,
                "first": stamp,
                "last": stamp,
                "since": now,
                "seen": [],
                "due": False,
            },
        )

    def add(self, kind, node, stamp, now):
        key = kind + " " + node
        # Windows are per direction, so an unposted opposite event could be
        # posted after this one and leave the channel stating the wrong state.
        stale = None
        if kind in OPPOSITE:
            stale = self.state["pending"].pop(OPPOSITE[kind] + " " + node, None)
        item = self.entry(key, stamp, now)
        if stale:
            item["n"] += stale.get("undone", 0)
            item["undone"] = item.get("undone", 0) + stale["n"]
            item["first"] = min(item["first"], stale["first"])
            # Inherited so that flapping faster than the settle time still posts.
            item["since"] = min(item["since"], stale["since"])
        item["n"] += 1
        item["last"] = stamp
        if kind == "link-down" and not item["due"]:
            item["seen"] = [t for t in item["seen"] if now - t < self.window(kind)] + [
                now
            ]
            item["due"] = len(item["seen"]) >= self.config["burst"]
        if self.cooling(key, kind, now):
            item["due"] = True

    def line(self, message, stamp, now):
        found = MEMBERS.search(message)
        if found:
            self.state["members"] = found.group(1).strip()
        down = self.state["down"]
        for kind, node, link in classify(message):
            if kind == "engine-start":
                down.clear()
            elif kind == "link-up":
                down.pop(node + "/" + link, None)
                down.pop(node + "/all", None)
            elif kind in ("link-down", "no-links"):
                down.setdefault(
                    node + "/" + link, {"since": now, "stamp": stamp, "alerted": False}
                )
                if kind == "link-down":
                    self.add(kind, node, stamp, now)
            else:
                self.add(kind, node, stamp, now)

    def tick(self, now):
        """Return the message that is due now, or None."""
        pending = self.state["pending"]
        for name, down in self.state["down"].items():
            if down["alerted"] or now - down["since"] < self.config["sustain"]:
                continue
            node = name.split("/")[0]
            item = self.entry("link-down " + node, down["stamp"], down["since"])
            item["due"] = True
            down["alerted"] = True

        lines = []
        for key in sorted(pending):
            kind, node = key.split(" ")
            item = pending[key]
            if kind == "link-down" and not item["due"]:
                item["seen"] = [t for t in item["seen"] if now - t < self.window(kind)]
                item["n"] = len(item["seen"])
                if not item["n"]:
                    del pending[key]
                continue
            if self.cooling(key, kind, now):
                continue
            if now - item["since"] < self.config["settle"]:
                continue
            lines.append(self.describe(kind, node, item))
            self.state["sent"][key] = now
            del pending[key]
        if not lines:
            return None
        if self.state["members"]:
            lines.append("members now: " + self.state["members"])
        return "**{}** corosync\n{}".format(self.host, "\n".join(lines))

    def describe(self, kind, node, item):
        text = {
            "joined": "node {} JOINED the membership",
            "left": "node {} LEFT the membership",
            "quorum-lost": "THIS HOST LOST QUORUM",
            "quorum-regained": "this host has quorum",
            "link-down": "node {} link down",
        }[kind].format(node)
        count = item["n"]
        if count > 1:
            text += ": {} events, {} suppressed, {} to {}".format(
                count, count - 1, clock(item["first"]), clock(item["last"])
            )
        else:
            text += " at " + clock(item["last"])
        if item.get("undone"):
            text += " (also {} unposted {})".format(
                item["undone"], UNPOSTED[OPPOSITE[kind]]
            )
        if kind == "link-down" and any(
            name.split("/")[0] == node for name in self.state["down"]
        ):
            text += " (still down)"
        return text


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Webhook:
    def __init__(self, url):
        self._url = url
        self._opener = urllib.request.build_opener(NoRedirect)

    def post(self, content):
        """Return ("ok" | "drop" | "retry", seconds to wait, short reason).

        Exception text can contain the URL, so only types and status codes
        leave this method.
        """
        try:
            request = urllib.request.Request(
                self._url,
                data=json.dumps(
                    {"content": content, "allowed_mentions": {"parse": []}}
                ).encode(),
                headers={
                    "Content-Type": "application/json",
                    # Discord's edge refuses urllib's default agent.
                    "User-Agent": "corosync-discord-alert/1",
                },
            )
            with self._opener.open(request, timeout=15):
                return "ok", 0, ""
        except urllib.error.HTTPError as error:
            reason = f"HTTP {error.code}"
            if error.code == 429:
                try:
                    wait = float(error.headers.get("Retry-After", 60))
                except ValueError:
                    wait = 60
                return "retry", min(max(wait, 1), 600), reason
            if error.code >= 500:
                return "retry", 0, reason
            return "drop", 0, reason
        except Exception as error:  # noqa: BLE001
            return "retry", 0, type(error).__name__


class Outbox:
    """Bounded, persisted queue drained by one sender thread."""

    def __init__(self, state, lock, changed, webhook, config):
        state.setdefault("outbox", [])
        state.setdefault("dropped", 0)
        self.state = state
        self.lock = lock
        self.changed = changed
        self.webhook = webhook
        self.config = config
        self.backoff = 0

    def put(self, content, now):
        with self.lock:
            items = self.state["outbox"]
            # The head may be in flight, so only later items are merged into.
            # This keeps a long outage from ending in a flood of messages.
            if (
                len(items) > 1
                and len(items[-1]["content"]) + len(content) < MAX_CONTENT
            ):
                items[-1]["content"] += "\n" + content
                # Expiry follows the newest line, which states the current state.
                items[-1]["at"] = now
            else:
                items.append({"content": content[:MAX_CONTENT], "at": now})
            while len(items) > MAX_OUTBOX:
                del items[1]
                self.state["dropped"] += 1
        self.changed.set()

    def send_one(self, now):
        """Try the oldest message and return how long to wait afterwards."""
        with self.lock:
            items = self.state["outbox"]
            while items and now - items[0]["at"] > MAX_AGE:
                items.pop(0)
                self.state["dropped"] += 1
                self.changed.set()
            if not items:
                return 1
            item = items[0]
            dropped = self.state["dropped"]
            content = item["content"]
            if now - item["at"] > 120:
                content += "\n(delayed, queued at {})".format(clock(item["at"]))
            if dropped:
                content += (
                    f"\n({dropped} earlier alerts were not delivered; see the journal)"
                )
        result, wait, reason = self.webhook.post(content)
        with self.lock:
            if result == "retry":
                self.backoff = min(max(self.backoff * 2, self.config["retry"]), 60)
                wait = wait or self.backoff
                log(f"delivery failed ({reason}), retrying in {wait}s")
                return wait
            self.backoff = 0
            if items and items[0] is item:
                items.pop(0)
            if result == "ok":
                self.state["dropped"] -= dropped
            else:
                self.state["dropped"] += 1
                log("alert dropped, webhook answered " + reason)
        self.changed.set()
        return 1

    def run(self, stop):
        while not stop.is_set():
            stop.wait(self.send_one(time.time()))


def load_state(path):
    try:
        with open(path, encoding="utf-8") as handle:
            return json.load(handle), None
    except FileNotFoundError:
        return {}, "watching corosync"
    except ValueError:
        return {}, "state file was unreadable; events while stopped are missed"


def save_state(path, state, lock):
    with lock:
        data = json.dumps(state)
    with open(path + ".tmp", "w", encoding="utf-8") as handle:
        handle.write(data)
        handle.flush()
        os.fsync(handle.fileno())
    os.replace(path + ".tmp", path)


class Saver:
    """Keep alerting from memory when the state cannot be written."""

    def __init__(self, path, state, lock):
        self.args = (path, state, lock)
        self.failing = False

    def save(self):
        """Return False if the state is still only in memory."""
        try:
            save_state(*self.args)
        except OSError as error:
            if not self.failing:
                log(f"cannot save state ({error.strerror}), still alerting")
            self.failing = True
            return False
        if self.failing:
            log("state saved again")
        self.failing = False
        return True


def journal_command(state):
    command = shlex.split(os.environ.get("CAD_JOURNALCTL", JOURNALCTL))
    command += ["--follow", "--no-tail", "--output=json"]
    if state.get("cursor"):
        return command + ["--after-cursor=" + state["cursor"]]
    return command + ["--since=@{}".format(int(state["since"]))]


def read_url():
    directory = os.environ.get("CREDENTIALS_DIRECTORY")
    if not directory:
        sys.exit("CREDENTIALS_DIRECTORY is not set")
    with open(os.path.join(directory, "webhook-url"), encoding="utf-8") as handle:
        url = handle.read().strip()
    if not url.startswith(("https://", "http://127.0.0.1:")):
        sys.exit("webhook-url must hold an https URL")
    return url


def main():
    number = lambda name, default: float(os.environ.get(name, default))
    config = {
        "window": number("CAD_WINDOW", 600),
        "link_window": number("CAD_LINK_WINDOW", 1800),
        "sustain": number("CAD_LINK_SUSTAIN", 30),
        "burst": number("CAD_LINK_BURST", 3),
        "settle": number("CAD_SETTLE", 5),
        "retry": number("CAD_RETRY", 5),
    }
    path = os.path.join(os.environ["STATE_DIRECTORY"], "state.json")
    webhook = Webhook(read_url())
    state, notice = load_state(path)
    state.setdefault("since", time.time())

    lock = threading.RLock()
    changed = threading.Event()
    stop = threading.Event()
    host = socket.gethostname()
    alerts = Alerts(state, host, config)
    saver = Saver(path, state, lock)
    outbox = Outbox(state, lock, changed, webhook, config)
    if notice:
        outbox.put(f"**{host}** {notice}", time.time())

    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    signal.signal(signal.SIGINT, lambda *_: stop.set())

    resumed = bool(state.get("cursor"))
    journal = subprocess.Popen(journal_command(state), stdout=subprocess.PIPE)
    records = queue.Queue(maxsize=1000)

    def read():
        for raw in journal.stdout:
            records.put(raw)
        records.put(None)

    threading.Thread(target=read, daemon=True).start()
    threading.Thread(target=outbox.run, args=(stop,), daemon=True).start()

    received = 0
    saved = ticked = 0.0
    status = 0
    while not stop.is_set():
        try:
            raw = records.get(timeout=0.2)
        except queue.Empty:
            raw = b""
        now = time.time()
        if raw is None:
            # systemd restarts the unit, which resumes from the saved cursor.
            code = journal.wait()
            log(f"journalctl exited with status {code}")
            # A negative status is a signal, which is how a stop looks.
            if resumed and code > 0 and not received:
                with lock:
                    state.pop("cursor", None)
                    state["since"] = state.get("last", state["since"])
                outbox.put(
                    f"**{host}** journal cursor was rejected; reading again "
                    "from the last event",
                    now,
                )
            status = int(code >= 0)
            break
        if raw:
            received += 1
            try:
                record = json.loads(raw)
                stamp = int(record["__REALTIME_TIMESTAMP"]) / 1e6
                message = record.get("MESSAGE") or ""
                # journalctl renders non-UTF-8 messages as a list of bytes.
                if isinstance(message, list):
                    message = bytes(message).decode("utf-8", "replace")
                with lock:
                    alerts.line(message, stamp, now)
                    state["cursor"] = record["__CURSOR"]
                    state["last"] = stamp
                changed.set()
            except (ValueError, KeyError, TypeError):
                log("skipped an unreadable journal record")
        if records.empty() or now - ticked >= 1:
            ticked = now
            with lock:
                content = alerts.tick(now)
            if content:
                outbox.put(content, now)
        if changed.is_set() and now - saved >= 1:
            changed.clear()
            saved = now
            if not saver.save():
                changed.set()

    saver.save()
    journal.terminate()
    return status


if __name__ == "__main__":
    sys.exit(main())
