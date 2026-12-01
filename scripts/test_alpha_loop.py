#!/usr/bin/env python3
"""Tests for alpha_loop.py: a throw-away git repo, a fake OpenRouter and webhook on localhost, and fake go, make,
sudo and systemctl commands. No network, no real service. Run: python3 scripts/test_alpha_loop.py"""
import http.server
import json
import os
import re
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from datetime import datetime, timezone
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import alpha_loop as al  # noqa: E402

REAL_REPO = Path(__file__).resolve().parent.parent
VPIN = "internal/models/common/vpin.go"
GO_SRC = """package common

import "math"

const toxicThreshold = 0.70

func clamp(v float64) float64 {
\treturn math.Min(v, toxicThreshold)
}
"""
YAML = """engine:
  mode: paper
  gc_percent: 100
models:
  buy_threshold: 0.65
exec:
  position_limit: 0.01   # gross cap
  daily_loss_limit: 10.0
"""
BENCH = "1x Baseline        100 ev/s        11.8 µs      {p99}     132.4 µs    14.3 µs     {drops}         11.0 MB   PASS\n"
FAKES = {
    "sudo": '[ -e "$CTL/nosudo" ] && { echo "sudo: a password is required"; exit 1; }\nshift; exec "$@"',
    "sync": "exit 0",
    "make": """echo "make $*" >> "$CTL/calls"
env > "$CTL/env"
[ -e "$CTL/term" ] && kill -TERM "$(cat "$CTL/term")" && sleep 5
[ -e "$CTL/touch" ] && echo x >> internal/paper/circuit_breaker.go
if grep -q BROKEN internal/models/common/vpin.go; then echo "vpin.go:7:2: undefined: BROKEN"; exit 2; fi""",
    "go": """echo "go $*" >> "$CTL/calls"
case "$1" in
  version) echo "  build vcs.revision=$(cat "$CTL/rev")";;
  test) if [ -e "$CTL/norace" ]; then echo "FATAL: ThreadSanitizer: unsupported VMA range"; exit 1; fi;;
  build) mkdir -p bin; { echo '#!/bin/sh'; echo "cat $CTL/bench"; echo "# $(grep toxicThreshold internal/models/common/vpin.go | head -1)"; } > bin/piquant; chmod +x bin/piquant;;
esac""",
    "systemctl": """echo "systemctl $*" >> "$CTL/calls"
case "$1" in
  show) echo "LoadState=$(cat "$CTL/load")"; echo "ActiveState=$(cat "$CTL/active")"; echo "NRestarts=$(cat "$CTL/nrestarts")";;
  is-active) cat "$CTL/active";;
  stop) echo inactive > "$CTL/active";;
  restart)
    [ -e "$CTL/norestart" ] && exit 1
    if [ -e "$CTL/after_restart" ] && [ ! -e "$CTL/restarted" ]; then . "$CTL/after_restart"; else echo active > "$CTL/active"; fi
    touch "$CTL/restarted";;
esac""",
}


def block(path, search, replace, diagnosis="DIAGNOSIS: threshold too loose\n"):
    return f"{diagnosis}FILE: {path}\n<<<SEARCH\n{search}\n===\n{replace}\n>>>REPLACE\n"


GOOD = block(VPIN, "const toxicThreshold = 0.70", "const toxicThreshold = 0.60")
BROKEN = block(VPIN, "const toxicThreshold = 0.70", "const toxicThreshold = BROKEN")


class Server(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path.startswith("/hook"):
            self.server.alerts.append(body["text"])
            status, out = 200, "ok"
        else:
            self.server.asked.append((body, dict(self.headers)))
            status, out = self.server.replies.pop(0) if self.server.replies else (503, "no more replies")
            if status == "sleep":
                time.sleep(out)
                return
            if status == 200 and not out.startswith("{"):
                out = json.dumps({"choices": [{"message": {"content": out}}], "usage": {"cost": 0}})
        self.send_response(status)
        self.end_headers()
        self.wfile.write(out.encode())

    def log_message(self, *_):
        pass


class Case(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        t = Path(self.tmp.name)
        self.repo, self.ctl, bindir = t / "repo", t / "ctl", t / "fakebin"
        for d in (self.repo, self.ctl, bindir):
            d.mkdir()
        for name, body in FAKES.items():
            (bindir / name).write_text("#!/bin/bash\n" + body + "\n")
            (bindir / name).chmod(0o755)
        for path, body in {VPIN: GO_SRC, "internal/models/common/vpin_test.go": GO_SRC, al.TCA: GO_SRC,
                           "internal/paper/circuit_breaker.go": "package paper\n", "scripts/alpha_loop.py": "x\n",
                           "configs/production.yaml": YAML, ".gitignore": "bin/\ndata/\n"}.items():
            (self.repo / path).parent.mkdir(parents=True, exist_ok=True)
            (self.repo / path).write_text(body)

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Server)
        self.server.daemon_threads = True
        self.server.alerts, self.server.asked, self.server.replies = [], [], []
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        url = f"http://127.0.0.1:{self.server.server_port}"

        self.audit = t / "audit.jsonl"
        self.env(PATH=f"{bindir}:{os.environ['PATH']}", CTL=str(self.ctl), HOME=str(t), PIQUANT_REPO_DIR=str(self.repo),
                 PIQUANT_AUDIT_PATH=str(self.audit), PIQUANT_ALERT_WEBHOOK=url + "/hook/s3cret-webhook",
                 OPENROUTER_API_KEY="sk-or-v1-THESECRETKEY", PIQUANT_SERVICE="", PIQUANT_BASE_BRANCH="",
                 GIT_CONFIG_NOSYSTEM="1")
        self.patch(OPENROUTER_URL=url + "/chat", INSTALL_PATH=str(t / "usr" / "piquant"), WATCHDOG_S=0.3)
        (t / "usr").mkdir()
        self.sh("git init -q -b main && git add -A && git -c user.name=t -c user.email=t@t commit -q -m base")
        self.first = self.sh("git rev-parse HEAD")
        self.ctl_set(load="loaded", active="active", nrestarts="0", bench=BENCH.format(p99="75.7 µs", drops=0),
                     rev=self.first)
        self.ctl_set(after_restart=self.restart_script())

    def env(self, **kw):
        for k, v in kw.items():
            old = os.environ.get(k)
            os.environ[k] = v
            self.addCleanup(lambda k=k, old=old: os.environ.pop(k, None) if old is None else os.environ.update({k: old}))

    def patch(self, **kw):
        for k, v in kw.items():
            self.addCleanup(setattr, al, k, getattr(al, k))
            setattr(al, k, v)

    def ctl_set(self, **kw):
        for k, v in kw.items():
            (self.ctl / k).write_text(v)

    def restart_script(self, fatal=0, active="active", record=True, nrestarts=0):
        rec = json.dumps(self.rec(fatal_errors=fatal, last_error="journal write: disk full" if fatal else ""))
        rec = re.sub(r'"timestamp": "[^"]*"', '"timestamp": "\'$(date -u +%Y-%m-%dT%H:%M:%SZ)\'"', rec)
        return (f"echo {active} > $CTL/active\n(sleep 0.1; echo {nrestarts} > $CTL/nrestarts"
                + (f"; echo '{rec}' >> {self.audit}" if record else "") + ") >/dev/null 2>&1 &\n")

    def sh(self, cmd):
        return subprocess.run(cmd, shell=True, cwd=self.repo, check=True, capture_output=True, text=True).stdout.strip()

    def rec(self, age=5, **kw):
        ts = datetime.fromtimestamp(time.time() - age, timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        return {"timestamp": ts, "equity": 200.0, "realized_pnl": 0.0, "max_drawdown": 0.01, "total_trades": 100,
                "win_rate": 0.55, "mean_spread_capture_bps": 1.0, "mean_markout_1s_bps": 0.2, "mean_markout_5s_bps": 0.2,
                "mean_markout_10s_bps": 0.2, "adverse_selection_bps": -0.8, "toxic_fill_ratio": 0.2,
                "circuit_state": "NORMAL", "current_regime": "LOW_VOL", "feed_down_sec": 0.0, "fatal_errors": 0,
                "adaptive_ensemble_weights": {"a": 0.5, "b": 0.5}, "last_error": "", **kw}

    def write_audit(self, *recs):
        self.audit.write_text("".join(json.dumps(r) + "\n" for r in recs))

    def toxic(self, **kw):
        self.write_audit(*[self.rec(toxic_fill_ratio=0.5, **kw)] * 3)

    def reply(self, *texts):
        self.server.replies += [(200, t) if isinstance(t, str) else t for t in texts]

    def loop(self, *argv):
        self.out = tempfile.TemporaryFile("w+")
        old, sys.stdout = sys.stdout, self.out
        try:
            return al.main(list(argv))
        finally:
            sys.stdout = old
            self.out.seek(0)
            self.log = self.out.read()
            self.out.close()

    def calls(self):
        return (self.ctl / "calls").read_text().splitlines() if (self.ctl / "calls").exists() else []

    def state(self):
        return json.loads((self.repo / "data" / "alpha_loop_state.json").read_text())

    def assert_untouched(self):
        self.assertEqual(self.sh("git rev-parse --abbrev-ref HEAD"), "main")
        self.assertEqual(self.sh("git rev-parse HEAD"), self.first)
        self.assertEqual(self.sh("git status --porcelain"), "")
        self.assertEqual(self.sh("git branch --format='%(refname:short)'"), "main")
        self.assertFalse([c for c in self.calls() if "restart" in c])


class KillSwitch(Case):
    def test_each_hard_error_stops_the_service(self):
        for kw in ({"fatal_errors": 1, "last_error": "journal write: disk full"}, {"circuit_state": "TRIPPED"},
                   {"circuit_state": "Tripped"}, {"feed_down_sec": 10.5}, {"max_drawdown": 0.051}):
            with self.subTest(kw):
                self.server.alerts.clear()
                self.write_audit(self.rec(), self.rec(toxic_fill_ratio=0.9, **kw))
                self.assertEqual(self.loop(), 2)
                self.assertIn("systemctl stop piquant-dryrun.service", self.calls())
                self.assertEqual(len(self.server.alerts), 1)
                alert = self.server.alerts[0]
                self.assertIn("URGENT", alert)
                self.assertIn("piquant-dryrun.service stopped", alert)
                self.assertIn(next(iter(kw)), alert)
                self.assertIn("equity 200.00", alert)
                self.assertIn(kw.get("last_error", "none"), alert)
                self.assertEqual(self.server.asked, [])
                self.assert_untouched()
                (self.repo / "data" / "alpha_loop_state.json").unlink()

    def test_limits_are_not_hit_at_the_edge(self):
        self.write_audit(self.rec(feed_down_sec=10.0, max_drawdown=0.05, fatal_errors=0))
        self.assertEqual(self.loop(), 0)
        self.assertFalse(self.calls())

    def test_only_the_newest_record_counts(self):
        self.write_audit(self.rec(fatal_errors=3), self.rec())
        self.assertEqual(self.loop(), 0)

    def test_same_snapshot_is_reported_once_but_always_stopped(self):
        self.write_audit(self.rec(fatal_errors=1))
        self.assertEqual([self.loop(), self.loop()], [2, 2])
        self.assertEqual(len(self.server.alerts), 1)
        self.assertEqual(sum("stop" in c for c in self.calls()), 2)

    def test_without_systemd_it_still_alerts(self):
        self.ctl_set(nosudo="")
        self.env(PIQUANT_SERVICE="x.service")
        self.write_audit(self.rec(fatal_errors=1))
        if os.geteuid() != 0:
            self.assertEqual(self.loop(), 2)
            self.assertIn("COULD NOT STOP x.service", self.server.alerts[0])

    def test_without_any_tools(self):
        self.write_audit(self.rec(fatal_errors=1))
        self.env(PATH="/nonexistent", OPENROUTER_API_KEY="", PIQUANT_ALERT_WEBHOOK="")
        self.assertEqual(self.loop(), 2)

    def test_works_with_a_damaged_state_file_and_keeps_it(self):
        (self.repo / "data").mkdir()
        (self.repo / "data" / "alpha_loop_state.json").write_text("{broken")
        self.write_audit(self.rec(fatal_errors=1))
        self.assertEqual(self.loop(), 2)
        self.assertIn("damaged", self.server.alerts[0])
        self.assertEqual((self.repo / "data" / "alpha_loop_state.json").read_text(), "{broken")
        self.toxic()
        self.assertEqual(self.loop(), 1)
        self.assertEqual(self.server.asked, [])

    def test_a_stopped_service_is_never_restarted_by_an_experiment(self):
        self.write_audit(self.rec(fatal_errors=1))
        self.loop()
        self.toxic()
        self.assertEqual(self.loop(), 0)
        self.assertIn("inactive", self.log)
        self.assertEqual(self.server.asked, [])


class Triggers(Case):
    def found(self, *recs):
        return sorted({k for k, _ in al.triggers(list(recs))})

    def test_each_trigger_and_its_edge(self):
        for kw, want in (
            ({"toxic_fill_ratio": 0.36}, "toxic_fills"), ({"toxic_fill_ratio": 0.35}, None),
            ({"adverse_selection_bps": -2.1}, "adverse_selection"), ({"adverse_selection_bps": -2.0}, None),
            ({"adverse_selection_bps": 5}, None),
            ({"mean_markout_1s_bps": -1.6}, "adverse_selection"), ({"mean_markout_1s_bps": -1.5}, None),
            ({"adaptive_ensemble_weights": {"a": 0.019, "b": 0.5}}, "regime_stagnation"),
            ({"adaptive_ensemble_weights": {"a": 0.02, "b": 0.85}}, None),
            ({"adaptive_ensemble_weights": {"a": 0.86, "b": 0.14}}, "regime_stagnation"),
            ({"adaptive_ensemble_weights": None}, None), ({"adaptive_ensemble_weights": {}}, None),
            ({"win_rate": 0.44, "total_trades": 20}, "low_win_rate"), ({"win_rate": 0.44, "total_trades": 19}, None),
            ({"win_rate": 0.45}, None),
        ):
            with self.subTest(kw):
                self.assertEqual(self.found(self.rec(**kw)), [want] if want else [])

    def test_must_hold_in_the_newest_three(self):
        bad, ok = self.rec(toxic_fill_ratio=0.9), self.rec()
        self.assertEqual(self.found(bad, ok, bad), [])
        self.assertEqual(self.found(ok, bad, bad), [])
        self.assertEqual(self.found(ok, bad, bad, bad), ["toxic_fills"])
        self.assertEqual(self.found(), [])

    def test_different_experts_do_not_add_up(self):
        a = self.rec(adaptive_ensemble_weights={"a": 0.01, "b": 0.5})
        b = self.rec(adaptive_ensemble_weights={"a": 0.5, "b": 0.01})
        self.assertEqual(self.found(a, b, a), [])

    def test_audit_reader_skips_torn_lines_and_keeps_20(self):
        self.audit.write_text('{"timestamp":"20\n' + "".join(json.dumps(self.rec(total_trades=i)) + "\n" for i in range(30))
                              + '[1]\n{"no":"ts"}\n{"timesta')
        recs = al.read_audit(self.audit)
        self.assertEqual([r["total_trades"] for r in recs], list(range(13, 30)))
        self.assertEqual(al.read_audit(self.audit.with_name("missing")), [])

    def test_healthy_and_missing_telemetry_do_nothing(self):
        self.assertEqual(self.loop(), 0)
        self.write_audit(self.rec())
        self.assertEqual(self.loop(), 0)
        self.assertEqual((self.server.asked, self.server.alerts), ([], []))
        self.assert_untouched()


class Preflight(Case):
    def blocked(self, why, **kw):
        self.toxic(**kw)
        self.reply(GOOD)
        self.assertEqual(self.loop(), 0)
        self.assertIn(why, self.log)
        self.assertEqual(self.server.asked, [])

    def test_stale_telemetry(self):
        self.blocked("minutes old", age=3600)

    def test_no_key(self):
        self.env(OPENROUTER_API_KEY="")
        self.blocked("OPENROUTER_API_KEY")

    def test_no_race_detector(self):
        (self.ctl / "norace").touch()
        self.blocked("unsupported VMA range")

    def test_service_not_active(self):
        self.ctl_set(active="failed")
        self.blocked("is failed")

    def test_wrong_branch(self):
        self.sh("git checkout -q -b work")
        self.blocked("checkout is on work")

    def test_dirty_tree(self):
        (self.repo / VPIN).write_text("mine")
        self.blocked("uncommitted changes")
        self.assertEqual((self.repo / VPIN).read_text(), "mine")

    def test_not_a_repo(self):
        self.env(PIQUANT_REPO_DIR=self.tmp.name)
        self.blocked("not a git checkout")

    def test_installed_binary_from_other_code(self):
        Path(al.INSTALL_PATH).write_text("bin")
        self.ctl_set(rev="f" * 40)
        self.blocked("a deploy would remove code")
        self.ctl_set(rev="")
        self.blocked("does not say which commit")
        for text, why in (("piquant " + "f" * 7, "a deploy would remove code"), ("commit unknown", "does not say"),
                          ("piquant v1\ncommit " + "f" * 7, "a deploy would remove code")):
            Path(al.INSTALL_PATH).write_text(f"#!/bin/sh\necho '{text}'\n")
            os.chmod(al.INSTALL_PATH, 0o755)
            self.blocked(why)
        Path(al.INSTALL_PATH).write_text(f"#!/bin/sh\necho 'piquant {self.first[:7]}'\n")
        self.toxic()
        self.assertEqual(self.loop(), 0)
        self.assertEqual(len(self.server.asked), 1)

    def test_first_experiment_needs_20_trades_too(self):
        self.blocked("only 0 new trades", total_trades=0, adaptive_ensemble_weights={"x": 0.01})

    def test_trades_are_counted_afresh_after_a_paper_reset(self):
        (self.repo / "data").mkdir()
        (self.repo / "data" / "alpha_loop_state.json").write_text('{"last_attempt_trades": 100}')
        self.blocked("only 3 new trades", total_trades=3)

    def test_waits_for_20_new_trades_after_an_experiment(self):
        (self.repo / "data").mkdir()
        (self.repo / "data" / "alpha_loop_state.json").write_text('{"last_attempt_trades": 100}')
        self.blocked("only 19 new trades", total_trades=119)
        self.server.replies.clear()
        self.toxic(total_trades=120)
        self.reply(GOOD)
        self.assertEqual(self.loop(), 0)
        self.assertEqual(len(self.server.asked), 1)

    def test_second_run_waits_while_one_is_active(self):
        import fcntl
        (self.repo / "data").mkdir()
        with open(self.repo / "data" / "alpha_loop.lock", "w") as f:
            fcntl.flock(f, fcntl.LOCK_EX)
            self.blocked("another run is active")

    def test_dry_run_changes_nothing(self):
        self.toxic(fatal_errors=1)
        self.reply(GOOD)
        self.assertEqual(self.loop("--dry-run"), 0)
        self.assertIn("would stop the service", self.log)
        self.toxic()
        self.loop("--dry-run")
        self.assertIn("would start an experiment", self.log)
        self.assertEqual((self.server.asked, self.server.alerts), ([], []))
        self.assertFalse((self.repo / "data").exists())
        self.assertFalse([c for c in self.calls() if "stop" in c or "make" in c])
        self.assertNotIn("THESECRETKEY", self.log)
        self.assert_untouched()


class Models(Case):
    def test_fallback_chain_order_and_failures(self):
        for bad in ((429, "slow down"), (500, "oops"), (502, "x"), (404, "gone"), (200, "{not json"),
                    (200, '{"error":{"message":"x"}}'), (200, '{"choices":[]}'),
                    (200, '{"choices":[{"message":{"content":null}}]}'), (200, "I think you should..."),
                    (200, GOOD.replace(">>>REPLACE", "")), (200, "")):
            with self.subTest(bad):
                self.server.asked.clear()
                self.server.replies[:] = [bad, bad, bad, (200, GOOD)]
                got = al.ask_model([], al.parse_reply)
                self.assertEqual(got[0], "openrouter/free")
                self.assertEqual([b["model"] for b, _ in self.server.asked], al.MODELS)

    def test_only_free_models_and_zero_price(self):
        self.assertEqual(al.MODELS, ["nvidia/nemotron-3-ultra-550b-a55b:free", "particle-ai/particle-1:free",
                                     "baidu/ernie-5.5-flash-preview:free", "openrouter/free"])
        self.reply(GOOD)
        al.ask_model([], al.parse_reply)
        self.assertEqual(self.server.asked[0][0]["provider"], {"max_price": {"prompt": 0, "completion": 0}})
        self.patch(MODELS=["openai/gpt-9"])
        with self.assertRaises(al.Stop):
            al.ask_model([], al.parse_reply)
        self.assertEqual(len(self.server.asked), 1)

    def test_a_reported_cost_stops_everything(self):
        self.reply((200, json.dumps({"choices": [{"message": {"content": GOOD}}], "usage": {"cost": 0.01}})))
        self.toxic()
        self.assertEqual(self.loop(), 1)
        self.assertEqual(len(self.server.asked), 1)
        self.assert_untouched()

    def test_timeout_moves_on(self):
        for lib in (al.requests, None):
            with self.subTest(lib):
                self.patch(MODEL_TIMEOUT_S=1, requests=lib)
                self.server.replies[:] = [("sleep", 3), (200, GOOD)]
                self.assertEqual(al.ask_model([], al.parse_reply)[0], al.MODELS[1])

    def test_network_down(self):
        self.patch(OPENROUTER_URL="http://127.0.0.1:1/x")
        self.toxic()
        self.assertEqual(self.loop(), 1)
        self.assertIn("no free model", self.server.alerts[0])
        self.assert_untouched()
        self.assertNotIn("last_attempt_trades", json.dumps(self.state()) if (self.repo / "data/alpha_loop_state.json").exists() else "")

    def test_stdlib_http_works_without_requests(self):
        self.patch(requests=None)
        self.reply((429, "x"), GOOD)
        self.assertEqual(al.ask_model([], al.parse_reply)[0], al.MODELS[1])
        self.assertTrue(al.notify("hello"))

    def test_no_secret_reaches_a_prompt(self):
        self.toxic(last_error="api_key=AKIASECRET sk-or-v1-THESECRETKEY " + os.environ["PIQUANT_ALERT_WEBHOOK"])
        self.reply(BROKEN, block(VPIN, "const toxicThreshold = BROKEN", "const toxicThreshold = 0.6"))
        self.assertEqual(self.loop(), 0)
        sent = json.dumps([b for b, _ in self.server.asked])
        for secret in ("THESECRETKEY", "AKIASECRET", "s3cret-webhook"):
            self.assertNotIn(secret, sent)
            self.assertNotIn(secret, self.log)
            self.assertNotIn(secret, json.dumps(self.server.alerts))
        self.assertIn("toxic_fill_ratio 0.500 > 0.35", sent)
        self.assertIn("const toxicThreshold = 0.70", sent)

    def test_child_processes_get_no_secrets(self):
        self.env(PIQUANT_LIVE_ARM="yes", MY_PASSWORD="p")
        self.toxic()
        self.reply(GOOD)
        self.assertEqual(self.loop(), 0)
        seen = (self.ctl / "env").read_text()
        for name in ("OPENROUTER_API_KEY", "PIQUANT_ALERT_WEBHOOK", "PIQUANT_LIVE_ARM", "MY_PASSWORD"):
            self.assertNotIn(name, seen)

    def test_run_kills_the_whole_group_on_timeout(self):
        t0 = time.time()
        rc, out = al.run(["bash", "-c", "sleep 30 & echo hi; sleep 30"], timeout=0.5)
        self.assertEqual(rc, 124)
        self.assertIn("hi", out)
        self.assertLess(time.time() - t0, 5)


class Edits(Case):
    def test_parser_accepts_common_drift(self):
        d, blocks = al.parse_reply("<think>hm</think>\n**DIAGNOSIS:** loose\n```go\nFILE: `configs/production.yaml`\n"
                                   "<<<<<<< SEARCH\r\na\n=======\nb\n\n>>>>>>> REPLACE\n```\n"
                                   "<<<SEARCH\nc\n===\n>>>REPLACE")
        self.assertIn("loose", d)
        self.assertEqual(blocks, [("configs/production.yaml", ["a"], ["b", ""]), ("configs/production.yaml", ["c"], [])])

    def test_parser_rejects_broken_blocks(self):
        for text in ("", "FILE: a.go\n", "<<<SEARCH\na\n===\nb\n>>>REPLACE", "FILE: a\n<<<SEARCH\na\n>>>REPLACE",
                     "FILE: a\n<<<SEARCH\na\n===\nb", "FILE: a\n<<<SEARCH\n<<<SEARCH\n===\n>>>REPLACE", ">>>REPLACE"):
            with self.subTest(text), self.assertRaises(al.BadEdit):
                al.parse_reply(text)

    def test_search_must_match_whole_lines_once(self):
        for search in ("const toxicThreshold = 0.71", "const toxicThreshold", " const toxicThreshold = 0.70", "", "\n",
                       "return math.Min(v, toxicThreshold)"):  # the real line starts with a tab
            with self.subTest(search), self.assertRaises(al.BadEdit):
                al.apply_blocks(self.repo, [(VPIN, search.split("\n"), ["x"])])
        (self.repo / VPIN).write_text("x\nx\nx\n")
        with self.assertRaises(al.BadEdit):
            al.apply_blocks(self.repo, [(VPIN, ["x"], ["y"])])

    def test_blocks_apply_in_order_and_keep_the_rest(self):
        got = al.apply_blocks(self.repo, [(VPIN, ["const toxicThreshold = 0.70"], ["const a = 1", "const b = 2"]),
                                          (VPIN, ["const b = 2"], [])])
        self.assertEqual(got[VPIN], GO_SRC.replace("const toxicThreshold = 0.70", "const a = 1"))

    def test_path_allowlist(self):
        for path in ("internal/paper/circuit_breaker.go", "scripts/alpha_loop.py", "/etc/piquant/secrets", "Makefile",
                     "internal/models/common/../../paper/circuit_breaker.go", "internal/models/common/vpin_test.go",
                     "internal/models/common/sub/x.go", "internal/models/mlofi/x.go", "configs/../Makefile",
                     "./internal/models/common/vpin.go", "configs/run.sh", "internal/paper/dryrun.go", "",
                     "internal/models/common/vpin.go\n", "deploy/piquant-alpha-loop.service", ".git/config",
                     "internal\\paper\\circuit_breaker.go", str(self.repo / VPIN)):
            with self.subTest(path), self.assertRaises(al.ForbiddenEdit):
                al.check_path(self.repo, path)
        for path in (VPIN, al.TCA, "configs/production.yaml"):
            al.check_path(self.repo, path)
        with self.assertRaises(al.BadEdit):
            al.check_path(self.repo, "internal/models/common/new.go")

    def test_links_are_refused(self):
        (self.repo / "configs/link.yaml").symlink_to("/etc/hostname")
        with self.assertRaises(al.ForbiddenEdit):
            al.check_path(self.repo, "configs/link.yaml")
        (self.repo / "internal/models/common/link.go").symlink_to(self.repo / "internal/paper/circuit_breaker.go")
        with self.assertRaises(al.ForbiddenEdit):
            al.check_path(self.repo, "internal/models/common/link.go")

    def test_go_code_gets_no_way_out(self):
        for new in ('import "os"', 'import"os"', 'import x "os/exec"', 'import _ "net/http"', 'import . "syscall"',
                    'import (\n\t"math"\n\t"os"\n)', 'import ("math"; "unsafe")', 'import /* a */ "os"',
                    '// /*\nimport "os"\n// */', '/* // */ import "os"', 'import `os`', 'import "\\x6fs"',
                    'import "C"', 'import "runtime/debug"', 'import "fmt"', 'import "plugin"'):
            with self.subTest(new), self.assertRaises(al.ForbiddenEdit):
                al.check_content(VPIN, GO_SRC, GO_SRC.replace('import "math"', new + '\nimport "math"', 1))
        for new in ("//go:linkname a b", "//go:build ignore", "// +build ignore", "//export F", "//go:embed x"):
            with self.subTest(new), self.assertRaises(al.ForbiddenEdit):
                al.check_content(VPIN, GO_SRC, new + "\n" + GO_SRC)
        al.check_content(VPIN, GO_SRC, GO_SRC.replace('import "math"', 'import (\n\t"math"\n\t"sort"\n\t"time"\n)'))
        al.check_content(VPIN, GO_SRC.replace("math", "fmt"), GO_SRC.replace("math", "fmt"))

    def test_config_safety_keys_are_frozen(self):
        for a, b in (("mode: paper", "mode: live"), ("position_limit: 0.01", "position_limit: 9"),
                     ("  daily_loss_limit: 10.0\n", ""), ("exec:\n", "exec2:\n"),
                     ("  gc_percent: 100\n", "  gc_percent: 100\n  position_limit: 5\n"),
                     ("gc_percent: 100", "gc_percent: 100\n  x: {daily_loss_limit: 1}"),
                     ("gc_percent: 100", "gc_percent: &a 100"), ("gc_percent: 100", "<<: *a"),
                     ("position_limit: 0.01   # gross cap", "# position_limit: 0.01")):
            with self.subTest(b), self.assertRaises(al.ForbiddenEdit):
                self.assertIn(a, YAML)
                al.check_content("configs/production.yaml", YAML, YAML.replace(a, b))
        al.check_content("configs/production.yaml", YAML, YAML.replace("buy_threshold: 0.65", "buy_threshold: 0.70"))
        al.check_content("configs/production.yaml", YAML, YAML.replace("gross cap", "cap"))

    def test_real_repo_files(self):
        for kind, names in al.RELEVANT.items():
            for n in names:
                self.assertTrue((REAL_REPO / al.COMMON / n).is_file(), n)
        files = [*REAL_REPO.glob("configs/*.yaml"), *(REAL_REPO / al.COMMON).glob("*.go"), REAL_REPO / al.TCA]
        for f in files:
            if f.name.endswith("_test.go"):
                continue
            path, text = str(f.relative_to(REAL_REPO)), f.read_text()
            al.check_path(REAL_REPO, path)
            al.check_content(path, text, text)
            self.assertEqual(al.redact(text), text, f"{path} would be shown to the model with holes")
        prod = (REAL_REPO / "configs/production.yaml").read_text()
        for key in ("mode: paper", "position_limit: 0.01", "max_order_qty: 0.002", "daily_loss_limit: 10.0",
                    "stale_latency_ms: 1500", "cooldown_ms: 500", "watchdog: true", "  infer: 3"):
            with self.subTest(key), self.assertRaises(al.ForbiddenEdit):
                self.assertIn(key, prod)
                al.check_content("configs/production.yaml", prod, prod.replace(key, key + "9"))

    def test_bench_parser(self):
        self.assertEqual(al.parse_bench("x\n" + BENCH.format(p99="75.7 µs", drops=0)), (75.7, 0))
        self.assertEqual(al.parse_bench(BENCH.format(p99="1.2 ms", drops=3)), (1200.0, 3))
        self.assertIsNone(al.parse_bench("10x Pressure 1 ev/s"))


class Experiments(Case):
    def test_good_edit_goes_live(self):
        self.toxic()
        self.reply(GOOD)
        self.assertEqual(self.loop(), 0, )
        self.assertIn("toxicThreshold = 0.60", (self.repo / VPIN).read_text())
        self.assertEqual(self.sh("git rev-parse --abbrev-ref HEAD"), "main")
        self.assertEqual(self.sh("git status --porcelain"), "")
        tag = self.sh("git tag")
        self.assertRegex(tag, r"^backup-\d+$")
        self.assertEqual(self.sh(f"git rev-parse {tag}"), self.first)
        self.assertEqual(self.sh("git branch --format='%(refname:short)'"), "main")
        self.assertIn("threshold too loose", self.sh("git log --format=%B"))
        self.assertIn("0.60", Path(al.INSTALL_PATH).read_text())
        self.assertIn("systemctl restart piquant-dryrun.service", self.calls())
        for cmd in ("make test", "make race", "go build -o bin/piquant ./cmd/piquant"):
            self.assertIn(cmd, self.calls())
        self.assertEqual(len(self.server.alerts), 1)
        alert = self.server.alerts[0]
        for text in ("HIGH PRIORITY / DRASTIC CODE MODIFIED", "threshold too loose", "+const toxicThreshold = 0.60",
                     "p99 75.7 µs", "toxic_fill_ratio 0.500 > 0.35",
                     f"git reset --hard {tag} && go build -o bin/piquant ./cmd/piquant && sudo install -Dm755 bin/piquant "
                     f"{al.INSTALL_PATH} && sudo systemctl restart piquant-dryrun.service"):
            self.assertIn(text, alert)
        st = self.state()
        self.assertEqual((st["last_attempt_trades"], st["pending_tag"]), (100, None))
        self.assertEqual(st["experiments"][0]["outcome"], "deployed")

    def test_small_config_edit_is_not_drastic(self):
        self.toxic()
        self.reply(block("configs/production.yaml", "  buy_threshold: 0.65", "  buy_threshold: 0.70"))
        self.assertEqual(self.loop(), 0)
        self.assertNotIn("DRASTIC", self.server.alerts[0])

    def test_large_config_edit_is_drastic(self):
        self.toxic()
        self.reply(block("configs/production.yaml", "  buy_threshold: 0.65",
                         "\n".join(["  buy_threshold: 0.65"] + [f"  k{i}: 1" for i in range(16)])))
        self.assertEqual(self.loop(), 0)
        self.assertIn("DRASTIC", self.server.alerts[0])

    def test_measurement_edit_is_flagged(self):
        self.toxic()
        self.reply(block(al.TCA, "const toxicThreshold = 0.70", "const toxicThreshold = 0.99"))
        self.assertEqual(self.loop(), 0)
        self.assertIn("MEASUREMENT", self.server.alerts[0])

    def test_repair_after_a_compile_error(self):
        self.toxic()
        self.reply(BROKEN, block(VPIN, "const toxicThreshold = BROKEN", "const toxicThreshold = 0.65",
                                 "DIAGNOSIS: typo fixed\n"))
        self.assertEqual(self.loop(), 0)
        feedback = self.server.asked[1][0]["messages"][-1]["content"]
        for text in ("undefined: BROKEN", "+const toxicThreshold = BROKEN", "repair 1 of 3"):
            self.assertIn(text, feedback)
        self.assertIn("0.65", (self.repo / VPIN).read_text())
        self.assertIn("typo fixed", self.server.alerts[0])

    def test_repair_after_a_search_mismatch_applies_nothing_first(self):
        self.toxic()
        two = block(VPIN, "const toxicThreshold = 0.70", "const toxicThreshold = 0.1") + block(VPIN, "not there", "x")
        self.reply(two, GOOD)
        self.assertEqual(self.loop(), 0)
        self.assertIn("matches 0 times", self.server.asked[1][0]["messages"][-1]["content"])
        self.assertIn("0.60", (self.repo / VPIN).read_text())

    def test_gives_up_after_three_repairs(self):
        self.toxic()
        again = block(VPIN, "const toxicThreshold = BROKEN", "const toxicThreshold = BROKEN // x")
        again2 = block(VPIN, "const toxicThreshold = BROKEN // x", "const toxicThreshold = BROKEN")
        self.reply(BROKEN, again, again2, again, GOOD)
        self.assertEqual(self.loop(), 1)
        self.assertEqual(len(self.server.asked), 4)
        self.assert_untouched()
        self.assertEqual(self.sh("git tag"), "")
        self.assertIn("all 3 repairs failed", self.server.alerts[-1])
        self.assertFalse(os.path.exists(al.INSTALL_PATH))
        self.assertIn("BROKEN", self.state()["experiments"][0]["diff"])
        # the next run learns from it, once there is something to judge
        self.toxic(total_trades=130)
        self.server.replies[:] = [(200, GOOD)]
        self.assertEqual(self.loop(), 0)
        self.assertIn("all 3 repairs failed", self.server.asked[-1][0]["messages"][1]["content"])

    def test_models_dying_during_repair(self):
        self.toxic()
        self.reply(BROKEN)
        self.assertEqual(self.loop(), 1)
        self.assert_untouched()

    def test_slow_dropping_or_unreadable_benchmark_fails(self):
        for bench in (BENCH.format(p99="1.0 ms", drops=0), BENCH.format(p99="75 µs", drops=1), "nothing"):
            with self.subTest(bench):
                self.ctl_set(bench=bench)
                self.toxic()
                self.server.replies[:] = [(200, GOOD)]
                self.assertEqual(self.loop(), 1)
                self.assert_untouched()
                (self.repo / "data" / "alpha_loop_state.json").unlink()

    def test_a_no_op_edit_is_not_deployed(self):
        self.toxic()
        self.reply(block(VPIN, "const toxicThreshold = 0.70", "const toxicThreshold = 0.70"))
        self.assertEqual(self.loop(), 1)
        self.assert_untouched()

    def test_touching_safety_ends_the_experiment_at_once(self):
        for reply in (block("internal/paper/circuit_breaker.go", "package paper", "package x"),
                      block("scripts/alpha_loop.py", "x", "y"),
                      block(VPIN, 'import "math"', 'import (\n\t"math"\n\t"os"\n)'),
                      GOOD + block("configs/production.yaml", "  daily_loss_limit: 10.0", "  daily_loss_limit: 999")):
            with self.subTest(reply):
                self.server.asked.clear()
                self.toxic()
                self.server.replies[:] = [(200, reply), (200, GOOD)]
                self.assertEqual(self.loop(), 1)
                self.assertEqual(len(self.server.asked), 1)
                self.assertNotIn("make test", self.calls())
                self.assert_untouched()
                (self.repo / "data" / "alpha_loop_state.json").unlink()

    def test_a_test_run_that_edits_other_files_is_refused(self):
        self.ctl_set(touch="")
        self.toxic()
        self.reply(GOOD)
        self.assertEqual(self.loop(), 1)
        self.assert_untouched()

    def test_stopped_by_a_human_during_the_run(self):
        self.toxic()
        self.reply(GOOD)
        real = al.Loop.verify
        self.addCleanup(setattr, al.Loop, "verify", real)
        al.Loop.verify = lambda s: (self.ctl_set(active="inactive"), real(s))[1]
        self.assertEqual(self.loop(), 1)
        self.assert_untouched()

    def test_base_moved_during_the_run(self):
        self.toxic()
        self.reply(GOOD)
        real = al.Loop.verify
        self.addCleanup(setattr, al.Loop, "verify", real)

        def verify(s):
            self.sh("git branch -f main $(git -c user.name=t -c user.email=t@t commit-tree -p main -m m main^{tree})")
            return real(s)
        al.Loop.verify = verify
        self.assertEqual(self.loop(), 1)
        self.assertIn("moved during the run", self.server.alerts[-1])
        self.assertNotIn("0.60", (self.repo / VPIN).read_text())

    def test_sigterm_cleans_up(self):
        self.ctl_set(term=str(os.getpid()))
        self.toxic()
        self.reply(GOOD)
        self.assertEqual(self.loop(), 1)
        self.assert_untouched()

    def test_without_the_service_it_merges_and_says_so(self):
        self.ctl_set(load="not-found")
        self.toxic()
        self.reply(GOOD)
        self.assertEqual(self.loop(), 0)
        self.assertIn("nothing was restarted", self.server.alerts[0])
        self.assertFalse([c for c in self.calls() if "restart" in c])
        self.assertEqual(self.state()["experiments"][0]["outcome"], "merged, not running")


class Watchdog(Case):
    def rolled_back(self, why):
        self.toxic()
        self.reply(GOOD)
        self.assertEqual(self.loop(), 1)
        self.assertEqual(self.sh("git rev-parse HEAD"), self.first)
        self.assertEqual(self.sh("git status --porcelain"), "")
        self.assertIn("0.70", Path(al.INSTALL_PATH).read_text(), "old binary not reinstalled")
        self.assertGreaterEqual(sum("systemctl restart" in c for c in self.calls()), 1)
        alert = self.server.alerts[-1]
        self.assertIn("URGENT", alert)
        self.assertIn(why, alert)
        self.assertIsNone(self.state()["pending_tag"])
        self.assertIn("rolled back", self.state()["experiments"][0]["outcome"])

    def test_crash(self):
        self.ctl_set(after_restart=self.restart_script(active="failed"))
        self.rolled_back("service is failed")

    def test_crash_loop(self):
        self.ctl_set(after_restart=self.restart_script(nrestarts=3))
        self.rolled_back("crashed and restarted")

    def test_fatal_error(self):
        self.ctl_set(after_restart=self.restart_script(fatal=2))
        self.rolled_back("disk full")

    def test_silence(self):
        self.ctl_set(after_restart=self.restart_script(record=False))
        self.rolled_back("no new audit record")

    def test_failed_rollback_stops_the_service(self):
        self.ctl_set(norestart="")
        self.toxic()
        self.reply(GOOD)
        self.assertEqual(self.loop(), 1)
        self.assertIn("ROLLBACK FAILED", self.server.alerts[-1])
        self.assertIn("systemctl stop piquant-dryrun.service", self.calls())
        self.assertEqual(self.sh("git rev-parse HEAD"), self.first)

    def test_sigterm_during_the_watchdog_rolls_back(self):
        self.patch(WATCHDOG_S=5)
        threading.Timer(2.5, lambda: os.kill(os.getpid(), 15)).start()
        self.rolled_back("interrupted")

    def test_power_cut_during_the_watchdog_is_undone_by_the_next_run(self):
        self.sh("git tag backup-1")
        (self.repo / VPIN).write_text(GO_SRC.replace("0.70", "0.60"))
        self.sh("git -c user.name=t -c user.email=t@t commit -q -am unverified")
        (self.repo / "data").mkdir()
        (self.repo / "data" / "alpha_loop_state.json").write_text('{"pending_tag": "backup-1"}')
        self.write_audit(self.rec())
        self.assertEqual(self.loop(), 1)
        self.assertEqual(self.sh("git rev-parse HEAD"), self.first)
        self.assertIn("cut off", self.server.alerts[0])
        self.assertIn("0.70", Path(al.INSTALL_PATH).read_text())
        self.assertEqual(self.loop(), 0)

    def test_power_cut_during_repair_leaves_a_branch_that_is_removed(self):
        self.sh("git checkout -q -b auto-improve-1")
        (self.repo / VPIN).write_text("half an edit")
        self.write_audit(self.rec())
        self.assertEqual(self.loop(), 0)
        self.assert_untouched()


class Webhook(Case):
    def test_payload_formats(self):
        text = "x" * 50000
        d = al.webhook_payload("https://discord.com/api/webhooks/1/a", text)
        self.assertEqual((len(d["content"]), d["allowed_mentions"]), (2000, {"parse": []}))
        self.assertIn("content", al.webhook_payload("https://discordapp.com/api/webhooks/1/a", "a"))
        t = al.webhook_payload("https://api.telegram.org/bot1:a/sendMessage?chat_id=2", text)
        self.assertEqual((list(t), len(t["text"])), (["text"], 4096))
        self.assertEqual(list(al.webhook_payload("https://hooks.slack.com/services/a/b/c", "a")), ["text"])

    def test_diff_is_cut_but_the_rollback_command_is_not(self):
        sent = []
        self.patch(http_post=lambda url, payload, *a, **k: (sent.append(payload), (204, ""))[1])
        for url, limit in (("https://discord.com/api/webhooks/1/a", 2000),
                           ("https://api.telegram.org/bot1:a/sendMessage?chat_id=2", 4096),
                           ("https://hooks.slack.com/services/a/b/c", 8000)):
            for head in ("Diagnosis: d\n", "D" * 9000):
                self.env(PIQUANT_ALERT_WEBHOOK=url)
                old, sys.stdout = sys.stdout, open(os.devnull, "w")
                try:
                    self.assertTrue(al.notify(head, "+```line\n" * 5000, "Rollback: git reset --hard backup-1 END"))
                finally:
                    sys.stdout.close()
                    sys.stdout = old
                text = sent[-1].get("content") or sent[-1]["text"]
                self.assertLessEqual(len(text), limit)
                self.assertTrue(text.endswith("backup-1 END"), text[-80:])
                self.assertEqual(text.count("```"), 2)
                if head.startswith("Diag"):
                    self.assertIn("[diff cut]", text)

    def test_webhook_errors_never_crash_the_loop(self):
        self.patch(http_post=lambda *a, **k: (_ for _ in ()).throw(OSError("down")))
        self.addCleanup(setattr, al.time, "sleep", al.time.sleep)
        al.time.sleep = lambda s: None
        self.write_audit(self.rec(fatal_errors=1))
        self.assertEqual(self.loop(), 2)


if __name__ == "__main__":
    unittest.main()
