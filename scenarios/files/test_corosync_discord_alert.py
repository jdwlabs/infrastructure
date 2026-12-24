"""Tests for corosync-discord-alert.py.

Run: python3 -m unittest discover -s scenarios/files -p 'test_*.py'
"""

import http.server
import importlib.util
import json
import os
import pathlib
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest

SCRIPT = pathlib.Path(__file__).with_name("corosync-discord-alert.py")
spec = importlib.util.spec_from_file_location("cad", SCRIPT)
cad = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cad)

DOWN = "  [KNET  ] link: host: 5 link: 0 is down"
NOLINKS = "  [KNET  ] host: host: 5 has no active links"
UP = "  [KNET  ] rx: host: 5 link: 0 is up"
LEFT = "  [TOTEM ] A new membership (1.2a3f) was formed. Members left: 5"
JOINED = "  [TOTEM ] A new membership (1.2a43) was formed. Members joined: 5"
MEMBERS4 = "  [QUORUM] Members[4]: 1 2 3 4"
MEMBERS5 = "  [QUORUM] Members[5]: 1 2 3 4 5"
LOST = (
    "  [QUORUM] This node is within the non-primary component and will "
    "NOT provide any services."
)
REGAINED = (
    "  [QUORUM] This node is within the primary component and will provide service."
)
NOISE = [
    "  [KNET  ] host: host: 5 (passive) best link: 0 (pri: 1)",
    "  [TOTEM ] Failed to receive the leave message. failed: 5",
    "  [MAIN  ] Completed service synchronization, ready to provide service.",
]
CONFIG = {
    "window": 600,
    "link_window": 1800,
    "sustain": 30,
    "burst": 3,
    "settle": 5,
    "retry": 0.05,
}


class AlertsTest(unittest.TestCase):
    def setUp(self):
        self.alerts = cad.Alerts({}, "pve1", CONFIG)
        self.now = 1000.0

    def feed(self, *lines):
        for line in lines:
            self.alerts.line(line, self.now, self.now)

    def after(self, seconds):
        self.now += seconds
        return self.alerts.tick(self.now)

    def test_classify(self):
        self.assertEqual(cad.classify(LEFT), [("left", "5", None)])
        self.assertEqual(
            cad.classify(
                "A new membership (1.5) was formed. Members joined: 1 2 left: 3"
            ),
            [("joined", "1", None), ("joined", "2", None), ("left", "3", None)],
        )
        self.assertEqual(cad.classify(LOST)[0][0], "quorum-lost")
        self.assertEqual(cad.classify(REGAINED)[0][0], "quorum-regained")
        for line in NOISE:
            self.assertEqual(cad.classify(line), [], line)

    def test_left_then_joined_each_post_promptly(self):
        self.feed(LEFT, MEMBERS4)
        first = self.after(6)
        self.assertIn("**pve1**", first)
        self.assertIn("node 5 LEFT", first)
        self.assertIn("members now: 1 2 3 4", first)
        self.feed(JOINED, MEMBERS5)
        self.assertIn("node 5 JOINED", self.after(6))

    def test_flapping_member_is_counted_when_the_window_closes(self):
        self.feed(LEFT)
        self.after(6)
        for _ in range(4):
            self.feed(LEFT)
        self.assertIsNone(self.after(60))
        self.assertIn("4 events, 3 suppressed", self.after(600))

    def run_timeline(self, events, until=3600):
        messages = []
        for second in range(until):
            if second in events:
                self.feed(events[second])
            messages.append(self.after(1))
        return [m for m in messages if m]

    def test_last_quorum_message_states_the_current_quorum(self):
        sent = self.run_timeline(
            {0: LOST, 20: REGAINED, 60: LOST, 80: REGAINED, 100: LOST}
        )
        self.assertIn("LOST QUORUM: 2 events", sent[-1])
        self.assertNotIn("has quorum", sent[-1])

    def test_last_membership_message_states_the_current_membership(self):
        sent = self.run_timeline(
            {0: LEFT, 20: JOINED, 60: LEFT, 80: JOINED, 100: LEFT}
        )
        self.assertIn("node 5 LEFT", sent[-1])
        self.assertNotIn("JOINED the", sent[-1])

    def test_flapping_faster_than_settle_still_posts(self):
        events = {s: LOST if s % 4 == 0 else REGAINED for s in range(0, 60, 2)}
        sent = self.run_timeline(events, until=30)
        self.assertTrue(sent)

    def test_single_recovered_blip_is_not_posted(self):
        self.feed(DOWN, NOLINKS, UP)
        self.assertIsNone(self.after(60))
        self.assertIsNone(self.after(3600))
        self.assertEqual(self.alerts.state["pending"], {})

    def test_sustained_link_down_posts_once(self):
        self.feed(DOWN, NOLINKS)
        self.assertIsNone(self.after(10))
        message = self.after(25)
        self.assertIn("node 5 link down at", message)
        self.assertIn("(still down)", message)
        self.assertIsNone(self.after(3600))

    def test_burst_is_one_message_and_the_tail_is_not_lost(self):
        messages = []
        for _ in range(400):
            self.feed(DOWN, NOLINKS, UP)
            messages.append(self.after(1))
        sent = [m for m in messages if m]
        self.assertEqual(len(sent), 1)
        self.assertIn("events", sent[0])
        tail = self.after(1800)
        total = sum(int(m.split(": ")[1].split()[0]) for m in (sent[0], tail))
        self.assertEqual(total, 400)
        self.assertIsNone(self.after(7200))

    def test_one_suppressed_event_is_still_flushed(self):
        self.feed(DOWN, UP, DOWN, UP, DOWN, UP)
        self.assertIsNotNone(self.after(6))
        self.feed(DOWN, UP)
        self.assertIsNone(self.after(60))
        self.assertIn("node 5 link down at", self.after(1800))

    def test_lost_quorum(self):
        self.feed(LOST)
        self.assertIn("THIS HOST LOST QUORUM", self.after(6))

    def test_restart_does_not_treat_downtime_as_link_down_time(self):
        state = {"down": {"5/0": {"since": 0, "stamp": 0, "alerted": False}}}
        alerts = cad.Alerts(state, "pve1", CONFIG)
        self.assertIsNone(alerts.tick(time.time() + 1))
        alerts.line(UP, time.time(), time.time())
        self.assertIsNone(alerts.tick(time.time() + 60))

    def test_restart_waits_for_the_opposite_event_before_posting(self):
        before = cad.Alerts({}, "pve1", CONFIG)
        before.line(LOST, time.time() - 60, time.time() - 60)
        alerts = cad.Alerts(before.state, "pve1", CONFIG)
        self.assertIsNone(alerts.tick(time.time() + 1))
        alerts.line(REGAINED, time.time(), time.time())
        self.assertNotIn("LOST QUORUM", alerts.tick(time.time() + 6))


class Hook(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__(("127.0.0.1", 0), Handler)
        self.replies = []
        self.posts = []
        threading.Thread(target=self.serve_forever, daemon=True).start()

    @property
    def url(self):
        return f"http://127.0.0.1:{self.server_port}/api/webhooks/1/SECRET"


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        status = self.server.replies.pop(0) if self.server.replies else 204
        if status == 204:
            self.server.posts.append(json.loads(body)["content"])
        self.send_response(status)
        if status == 429:
            self.send_header("Retry-After", "1")
        self.end_headers()

    def log_message(self, *args):
        pass


class DeliveryTest(unittest.TestCase):
    def setUp(self):
        self.hook = Hook()
        self.addCleanup(self.hook.server_close)
        self.addCleanup(self.hook.shutdown)

    def outbox(self, url):
        return cad.Outbox(
            {}, threading.RLock(), threading.Event(), cad.Webhook(url), CONFIG
        )

    def test_429_waits_and_keeps_the_message(self):
        self.hook.replies = [429]
        outbox = self.outbox(self.hook.url)
        outbox.put("a", time.time())
        self.assertEqual(outbox.send_one(time.time()), 1)
        self.assertEqual(len(outbox.state["outbox"]), 1)
        outbox.send_one(time.time())
        self.assertEqual(self.hook.posts, ["a"])

    def test_no_network_backs_off_and_stays_bounded(self):
        outbox = self.outbox("http://127.0.0.1:1/SECRET")
        for index in range(1000):
            outbox.put("x" * 1500 + str(index), time.time())
        waits = [outbox.send_one(time.time()) for _ in range(20)]
        self.assertEqual(max(waits), 60)
        self.assertEqual(len(outbox.state["outbox"]), cad.MAX_OUTBOX)
        self.assertEqual(outbox.state["dropped"], 900)
        outbox.send_one(time.time() + cad.MAX_AGE + 1)
        self.assertEqual(outbox.state["outbox"], [])

    def test_backlog_is_merged(self):
        outbox = self.outbox(self.hook.url)
        for index in range(20):
            outbox.put(f"line {index}", time.time())
        self.assertEqual(len(outbox.state["outbox"]), 2)

    def test_long_outage_keeps_the_latest_alert(self):
        outbox = self.outbox(self.hook.url)
        start = time.time()
        for hours, text in ((0, "first"), (1, "second"), (23.5, "lost quorum")):
            outbox.put(text, start + hours * 3600)
        outbox.send_one(start + 26 * 3600)
        self.assertIn("lost quorum", "\n".join(self.hook.posts))
        self.assertIn("1 earlier alerts were not delivered", self.hook.posts[0])

    def test_revoked_webhook_drops_and_reports(self):
        self.hook.replies = [404]
        outbox = self.outbox(self.hook.url)
        outbox.put("a", time.time())
        outbox.put("b", time.time())
        outbox.send_one(time.time())
        outbox.send_one(time.time())
        self.assertIn("1 earlier alerts were not delivered", self.hook.posts[0])
        self.assertEqual(outbox.state["dropped"], 0)

    def test_redirect_is_not_success(self):
        self.hook.replies = [302]
        self.assertEqual(cad.Webhook(self.hook.url).post("a")[0], "drop")

    def test_bad_url_is_not_echoed(self):
        result = cad.Webhook("https://[SECRET").post("a")
        self.assertNotIn("SECRET", str(result))


# Stands in for journalctl: honours --after-cursor over a growing file.
FAKE_JOURNAL = """
import json, sys, time
path = sys.argv[1]
cursor = [a.split("=", 1)[1] for a in sys.argv if a.startswith("--after-cursor=")]
if cursor == ["bad"]:
    sys.exit(1)
position = int(cursor[0]) if cursor else 0
while True:
    lines = open(path).read().splitlines()
    for number, line in enumerate(lines[position:], position + 1):
        print(json.dumps({"__CURSOR": str(number), "MESSAGE": line,
                          "__REALTIME_TIMESTAMP": str(int(time.time() * 1e6))}),
              flush=True)
    position = max(position, len(lines))
    time.sleep(0.05)
"""


class ProcessTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = pathlib.Path(directory.name)
        self.hook = Hook()
        self.addCleanup(self.hook.server_close)
        self.addCleanup(self.hook.shutdown)
        (self.dir / "webhook-url").write_text(self.hook.url + "\n")
        (self.dir / "fake.py").write_text(FAKE_JOURNAL)
        self.journal = self.dir / "journal"
        self.journal.write_text("")
        self.logs = self.dir / "log"

    def start(self):
        env = dict(
            os.environ,
            CREDENTIALS_DIRECTORY=str(self.dir),
            STATE_DIRECTORY=str(self.dir),
            CAD_JOURNALCTL="{} {} {}".format(
                sys.executable, self.dir / "fake.py", self.journal
            ),
            CAD_SETTLE="0.3",
            CAD_RETRY="0.1",
            CAD_LINK_SUSTAIN="60",
        )
        with self.logs.open("a") as handle:
            process = subprocess.Popen(
                [sys.executable, str(SCRIPT)], env=env, stderr=handle, stdout=handle
            )
        self.addCleanup(process.kill)
        return process

    def stop(self, process):
        process.send_signal(signal.SIGTERM)
        self.assertEqual(process.wait(timeout=10), 0)

    def write(self, *lines):
        with self.journal.open("a") as handle:
            handle.write("".join(line + "\n" for line in lines))

    def wait_for(self, text):
        deadline = time.time() + 15
        while time.time() < deadline:
            if any(text in post for post in self.hook.posts):
                return
            time.sleep(0.05)
        self.fail(f"no post with {text!r}: {self.hook.posts} {self.logs.read_text()}")

    def test_delivery_resume_and_replay(self):
        self.hook.replies = [429, 500]
        process = self.start()
        self.wait_for("watching corosync")
        self.write(LEFT, MEMBERS4)
        self.wait_for("node 5 LEFT")
        self.stop(process)

        # Written while stopped: replayed once, as one summary.
        self.write(*[DOWN, UP] * 500)
        self.write(JOINED, MEMBERS5)
        seen = len(self.hook.posts)
        process = self.start()
        self.wait_for("node 5 JOINED")
        self.wait_for("500 events, 499 suppressed")
        time.sleep(1)
        self.stop(process)

        replayed = self.hook.posts[seen:]
        self.assertLessEqual(len(replayed), 2, replayed)
        self.assertFalse(any("LEFT" in post for post in replayed), replayed)
        self.assertNotIn("SECRET", self.logs.read_text())
        self.assertNotIn("SECRET", (self.dir / "state.json").read_text())

    def test_unwritable_state_keeps_alerting_without_repeats(self):
        # A directory in the way of the temporary file fails every save, even as root.
        blocker = self.dir / "state.json.tmp"
        blocker.mkdir()
        process = self.start()
        self.wait_for("watching corosync")
        self.write(LEFT)
        self.wait_for("node 5 LEFT")
        time.sleep(1.5)
        self.write(JOINED)
        self.wait_for("node 5 JOINED")
        time.sleep(1.5)
        self.assertIsNone(process.poll(), self.logs.read_text())
        self.assertEqual(len(self.hook.posts), 3, self.hook.posts)
        self.assertEqual(self.logs.read_text().count("cannot save state"), 1)
        blocker.rmdir()
        self.stop(process)
        self.assertIn("cursor", json.loads((self.dir / "state.json").read_text()))

    def test_stopping_the_whole_group_keeps_the_cursor(self):
        # systemd stops the unit by signalling journalctl and the script alike.
        (self.dir / "state.json").write_text(
            json.dumps({"cursor": "0", "since": time.time()})
        )
        (self.dir / "fake.py").write_text(
            "import os, signal, time\n"
            "time.sleep(1)\n"
            "os.kill(os.getpid(), signal.SIGTERM)\n"
        )
        process = self.start()
        process.wait(timeout=10)
        state = json.loads((self.dir / "state.json").read_text())
        self.assertEqual(state.get("cursor"), "0")

    def test_rejected_cursor_recovers(self):
        (self.dir / "state.json").write_text(
            json.dumps({"cursor": "bad", "since": time.time()})
        )
        self.assertEqual(self.start().wait(timeout=10), 1)
        state = json.loads((self.dir / "state.json").read_text())
        self.assertNotIn("cursor", state)
        process = self.start()
        self.wait_for("journal cursor was rejected")
        self.stop(process)


if __name__ == "__main__":
    unittest.main()
