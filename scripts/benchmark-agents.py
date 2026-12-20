#!/usr/bin/env python3
"""Sequentieller Token- und Kosten-Benchmark fuer s0lite (before/after), pi, agy, codex und claude."""

import argparse
import json
import os
import shutil
import subprocess
import tempfile
import time
from collections import defaultdict
from datetime import datetime, timezone
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent


# ---------------------------------------------------------------------------
# Task 1: log_pipeline (40 JSONL-Dateien, SLA-Aggregation, JSON + Markdown)
# ---------------------------------------------------------------------------
def setup_log_pipeline(ws: Path) -> dict:
    (ws / "config").mkdir(parents=True, exist_ok=True)
    (ws / "logs").mkdir(parents=True, exist_ok=True)

    services_cfg = {
        "auth": {"owner": "team-iam", "p95_max_ms": 120, "error_rate_max": 0.02},
        "billing": {"owner": "team-pay", "p95_max_ms": 180, "error_rate_max": 0.01},
        "search": {"owner": "team-core", "p95_max_ms": 150, "error_rate_max": 0.03},
        "ingest": {"owner": "team-data", "p95_max_ms": 200, "error_rate_max": 0.02},
    }
    (ws / "config" / "services.json").write_text(json.dumps(services_cfg, indent=2) + "\n")

    svc_names = ["auth", "billing", "search", "ingest"]
    endpoints = {
        "auth": ["/login", "/refresh", "/verify"],
        "billing": ["/charge", "/refund", "/invoice"],
        "search": ["/query", "/suggest"],
        "ingest": ["/push", "/batch"],
    }
    tiers = ["free", "pro", "enterprise"]

    stats = {s: {"total": 0, "errors": 0, "latencies": [], "bytes": 0} for s in svc_names}
    ep_latencies = defaultdict(list)

    for day in range(1, 41):
        lines = []
        for idx in range(100):
            svc = svc_names[(day + idx) % len(svc_names)]
            ep = endpoints[svc][(day * 3 + idx) % len(endpoints[svc])]
            tier = tiers[(day + idx * 2) % len(tiers)]
            # billing bekommt absichtlich mehr Errors & hohe Latenz; search hohe Latenz
            if svc == "billing" and idx % 20 == 0:
                status = 502
            elif svc == "ingest" and idx % 80 == 0:
                status = 500
            else:
                status = 200
            base_lat = 40 + ((day * 7 + idx * 13) % 100)
            if svc == "billing":
                base_lat += 110
            elif svc == "search" and idx % 5 == 0:
                base_lat += 130
            nbytes = 256 + ((day * 17 + idx * 29) % 4096)
            rec = {
                "ts": f"2026-11-{(day - 1) % 28 + 1:02d}T{idx % 24:02d}:00:00Z",
                "service": svc,
                "endpoint": ep,
                "status": status,
                "latency_ms": base_lat,
                "user_tier": tier,
                "bytes": nbytes,
            }
            lines.append(json.dumps(rec))
            st = stats[svc]
            st["total"] += 1
            if status >= 500:
                st["errors"] += 1
            st["latencies"].append(base_lat)
            st["bytes"] += nbytes
            if status < 500:
                ep_latencies[f"{svc}:{ep}"].append(base_lat)
        (ws / "logs" / f"day_{day:02d}.jsonl").write_text("\n".join(lines) + "\n")

    expected_services = {}
    violating = []
    for svc in sorted(svc_names):
        st = stats[svc]
        lats = sorted(st["latencies"])
        # Nearest-rank p95: ceil(0.95 * N) - 1
        p95_idx = max(0, int((0.95 * len(lats)) + 0.999999) - 1)
        p95 = lats[p95_idx]
        err_rate = round(st["errors"] / st["total"], 4)
        cfg = services_cfg[svc]
        sla_violated = (err_rate > cfg["error_rate_max"]) or (p95 > cfg["p95_max_ms"])
        if sla_violated:
            violating.append(svc)
        expected_services[svc] = {
            "total_requests": st["total"],
            "error_count": st["errors"],
            "error_rate": err_rate,
            "p95_latency_ms": p95,
            "total_bytes": st["bytes"],
            "sla_violated": sla_violated,
        }

    top_ep = sorted(
        (
            {"service_endpoint": k, "mean_latency_ms": round(sum(v) / len(v), 2)}
            for k, v in ep_latencies.items()
        ),
        key=lambda x: (-x["mean_latency_ms"], x["service_endpoint"]),
    )[:3]

    return {"services": expected_services, "top_slowest_endpoints": top_ep, "violating": violating}


def check_log_pipeline(ws: Path, expected: dict, _assistant: str) -> bool:
    rp = ws / "report.json"
    sp = ws / "SUMMARY.md"
    if not rp.exists() or not sp.exists():
        return False
    try:
        got = json.loads(rp.read_text())
    except Exception:
        return False

    if "services" not in got or "top_slowest_endpoints" not in got:
        return False
    for svc, exp_vals in expected["services"].items():
        g = got["services"].get(svc)
        if not isinstance(g, dict):
            return False
        if (
            g.get("total_requests") != exp_vals["total_requests"]
            or g.get("error_count") != exp_vals["error_count"]
            or abs(float(g.get("error_rate", -1)) - exp_vals["error_rate"]) > 1e-4
            or g.get("p95_latency_ms") != exp_vals["p95_latency_ms"]
            or g.get("total_bytes") != exp_vals["total_bytes"]
            or bool(g.get("sla_violated")) != exp_vals["sla_violated"]
        ):
            return False

    got_top = got.get("top_slowest_endpoints", [])
    if len(got_top) != 3:
        return False
    for g_ep, e_ep in zip(got_top, expected["top_slowest_endpoints"]):
        if g_ep.get("service_endpoint") != e_ep["service_endpoint"]:
            return False
        if abs(float(g_ep.get("mean_latency_ms", -1)) - e_ep["mean_latency_ms"]) > 0.05:
            return False

    summary_txt = sp.read_text().lower()
    for svc in expected["violating"]:
        if svc not in summary_txt:
            return False
    return True


# ---------------------------------------------------------------------------
# Task 2: go_bugfix_feature (Mehrdatei-Go-Projekt: 3 Bugs + neues Feature)
# ---------------------------------------------------------------------------
def setup_go_bugfix_feature(ws: Path) -> None:
    (ws / "go.mod").write_text("module example.com/ledger\n\ngo 1.22\n")
    pkg = ws / "internal" / "ledger"
    pkg.mkdir(parents=True, exist_ok=True)
    td = ws / "testdata"
    td.mkdir(parents=True, exist_ok=True)

    (pkg / "errors.go").write_text(
        'package ledger\n\nimport "errors"\n\n'
        'var (\n'
        '\tErrInvalidAmount = errors.New("amount must be positive")\n'
        '\tErrUnknownCurrency = errors.New("unknown currency")\n'
        ')\n'
    )
    (pkg / "currency.go").write_text(
        'package ledger\n\n'
        '// ConvertCents converts amountCents using rateNum/rateDen with nearest-half-up rounding.\n'
        'func ConvertCents(amountCents int64, rateNum, rateDen int64) int64 {\n'
        '\t// BUG: integer division before multiplication loses precision\n'
        '\treturn (amountCents / rateDen) * rateNum\n'
        '}\n'
    )
    (pkg / "tx.go").write_text(
        'package ledger\n\n'
        'type Tx struct {\n'
        '\tID          string `json:"id"`\n'
        '\tAccountID   string `json:"account_id"`\n'
        '\tCurrency    string `json:"currency"`\n'
        '\tAmountCents int64  `json:"amount_cents"`\n'
        '\tType        string `json:"type"` // "credit", "debit", "reversal"\n'
        '}\n'
    )
    (pkg / "account.go").write_text(
        'package ledger\n\n'
        'type AccountBalance struct {\n'
        '\tAccountID    string\n'
        '\tCurrency     string\n'
        '\tBalanceCents int64\n'
        '}\n'
    )
    (pkg / "batch.go").write_text(
        'package ledger\n\n'
        'type Ledger struct {\n'
        '\tbalances map[string]AccountBalance\n'
        '}\n\n'
        'func NewLedger() *Ledger {\n'
        '\treturn &Ledger{balances: make(map[string]AccountBalance)}\n'
        '}\n\n'
        '// ApplyBatch applies transactions. Negative or zero amounts must return ErrInvalidAmount.\n'
        '// "credit" adds AmountCents, "debit" subtracts AmountCents, "reversal" subtracts AmountCents.\n'
        'func (l *Ledger) ApplyBatch(txs []Tx) error {\n'
        '\tfor _, tx := range txs {\n'
        '\t\t// BUG: ignores <= 0 amounts instead of returning ErrInvalidAmount\n'
        '\t\tif tx.AmountCents <= 0 {\n'
        '\t\t\tcontinue\n'
        '\t\t}\n'
        '\t\tab := l.balances[tx.AccountID]\n'
        '\t\tab.AccountID = tx.AccountID\n'
        '\t\tab.Currency = tx.Currency\n'
        '\t\tswitch tx.Type {\n'
        '\t\tcase "credit":\n'
        '\t\t\tab.BalanceCents += tx.AmountCents\n'
        '\t\tcase "debit", "reversal":\n'
        '\t\t\tab.BalanceCents -= tx.AmountCents\n'
        '\t\t}\n'
        '\t\tl.balances[tx.AccountID] = ab\n'
        '\t}\n'
        '\treturn nil\n'
        '}\n'
    )
    (pkg / "report.go").write_text(
        'package ledger\n\n'
        '// SummaryByAccount returns sorted AccountBalance entries.\n'
        'func (l *Ledger) SummaryByAccount() []AccountBalance {\n'
        '\t// BUG: unsorted map iteration\n'
        '\tout := make([]AccountBalance, 0, len(l.balances))\n'
        '\tfor _, ab := range l.balances {\n'
        '\t\tout = append(out, ab)\n'
        '\t}\n'
        '\treturn out\n'
        '}\n'
    )
    (pkg / "ledger_test.go").write_text(
        'package ledger\n\n'
        'import (\n'
        '\t"bytes"\n'
        '\t"errors"\n'
        '\t"testing"\n'
        ')\n\n'
        'func TestConvertCents(t *testing.T) {\n'
        '\tgot := ConvertCents(105, 110, 100)\n'
        '\tif got != 116 {\n'
        '\t\tt.Fatalf("ConvertCents(105, 110, 100) = %d, want 116", got)\n'
        '\t}\n'
        '\tgot2 := ConvertCents(100, 110, 100)\n'
        '\tif got2 != 110 {\n'
        '\t\tt.Fatalf("ConvertCents(100, 110, 100) = %d, want 110", got2)\n'
        '\t}\n'
        '}\n\n'
        'func TestApplyBatchRejectsNonPositiveAndSorts(t *testing.T) {\n'
        '\tl := NewLedger()\n'
        '\terr := l.ApplyBatch([]Tx{{ID: "1", AccountID: "acc-b", Currency: "EUR", AmountCents: -5, Type: "credit"}})\n'
        '\tif !errors.Is(err, ErrInvalidAmount) {\n'
        '\t\tt.Fatalf("expected ErrInvalidAmount, got %v", err)\n'
        '\t}\n'
        '\tif err := l.ApplyBatch([]Tx{\n'
        '\t\t{ID: "2", AccountID: "acc-z", Currency: "EUR", AmountCents: 500, Type: "credit"},\n'
        '\t\t{ID: "3", AccountID: "acc-a", Currency: "EUR", AmountCents: 300, Type: "credit"},\n'
        '\t\t{ID: "4", AccountID: "acc-a", Currency: "EUR", AmountCents: 100, Type: "reversal"},\n'
        '\t}); err != nil {\n'
        '\t\tt.Fatalf("unexpected err: %v", err)\n'
        '\t}\n'
        '\tsum := l.SummaryByAccount()\n'
        '\tif len(sum) != 2 || sum[0].AccountID != "acc-a" || sum[0].BalanceCents != 200 || sum[1].AccountID != "acc-z" {\n'
        '\t\tt.Fatalf("unexpected sorted summary: %+v", sum)\n'
        '\t}\n'
        '}\n\n'
        'func TestExportCSV(t *testing.T) {\n'
        '\tl := NewLedger()\n'
        '\tif err := l.ApplyBatch([]Tx{\n'
        '\t\t{ID: "1", AccountID: "b", Currency: "USD", AmountCents: 250, Type: "credit"},\n'
        '\t\t{ID: "2", AccountID: "a", Currency: "EUR", AmountCents: 100, Type: "credit"},\n'
        '\t}); err != nil {\n'
        '\t\tt.Fatal(err)\n'
        '\t}\n'
        '\tvar buf bytes.Buffer\n'
        '\tif err := l.ExportCSV(&buf); err != nil {\n'
        '\t\tt.Fatal(err)\n'
        '\t}\n'
        '\twant := "account_id,currency,balance_cents\\na,EUR,100\\nb,USD,250\\n"\n'
        '\tif buf.String() != want {\n'
        '\t\tt.Fatalf("ExportCSV = %q, want %q", buf.String(), want)\n'
        '\t}\n'
        '}\n'
    )
    return None


def check_go_bugfix_feature(ws: Path, _expected, _assistant: str) -> bool:
    res = subprocess.run(["go", "test", "-race", "./..."], cwd=ws, capture_output=True, text=True)
    return res.returncode == 0


# ---------------------------------------------------------------------------
# Task 3: repo_audit_refactor (12 Python-Services + Shared Validator + Tests)
# ---------------------------------------------------------------------------
def setup_repo_audit_refactor(ws: Path) -> None:
    (ws / "shared").mkdir(parents=True, exist_ok=True)
    (ws / "services").mkdir(parents=True, exist_ok=True)
    (ws / "tests").mkdir(parents=True, exist_ok=True)

    (ws / "shared" / "__init__.py").write_text("")
    (ws / "shared" / "validator.py").write_text(
        'def validate_payload(data: dict, strict: bool = False) -> bool:\n'
        '    if not isinstance(data, dict):\n'
        '        return False\n'
        '    if strict and "id" not in data:\n'
        '        return False\n'
        '    return True\n'
    )

    for i in range(1, 13):
        sdir = ws / "services" / f"svc_{i:02d}"
        sdir.mkdir(parents=True, exist_ok=True)
        (sdir / "__init__.py").write_text("")
        (sdir / "config.json").write_text(
            json.dumps({"service": f"svc_{i:02d}", "timeout_ms": 1000 + i * 100}, indent=2) + "\n"
        )
        (sdir / "handler.py").write_text(
            'import json\n'
            'from pathlib import Path\n'
            'from shared.validator import validate_payload\n\n'
            'def handle(payload: dict) -> dict:\n'
            '    cfg = json.loads((Path(__file__).parent / "config.json").read_text())\n'
            '    ok = validate_payload(payload, strict=False)\n'
            '    return {"ok": ok, "timeout": cfg["timeout_ms"]}\n'
        )

    (ws / "tests" / "test_services.py").write_text(
        'import unittest\n'
        'from shared.validator import validate_payload\n'
        'from services.svc_01.handler import handle as h01\n'
        'from services.svc_12.handler import handle as h12\n\n'
        'class TestServices(unittest.TestCase):\n'
        '    def test_validator_mode(self):\n'
        '        self.assertTrue(validate_payload({"id": 1}, mode="strict"))\n'
        '        self.assertFalse(validate_payload({}, mode="strict"))\n'
        '        self.assertTrue(validate_payload({}, mode="lenient"))\n'
        '        with self.assertRaises(ValueError):\n'
        '            validate_payload({}, mode="invalid")\n\n'
        '    def test_handlers(self):\n'
        '        self.assertFalse(h01({})["ok"])\n'
        '        self.assertEqual(h01({"id": 1})["timeout"], 1100)\n'
        '        self.assertEqual(h12({"id": 1})["timeout"], 2200)\n\n'
        'if __name__ == "__main__":\n'
        '    unittest.main()\n'
    )
    return None


def check_repo_audit_refactor(ws: Path, _expected, _assistant: str) -> bool:
    res = subprocess.run(
        ["python3", "-m", "unittest", "discover", "-s", "tests"],
        cwd=ws,
        capture_output=True,
        text=True,
    )
    if res.returncode != 0:
        return False
    for i in range(1, 13):
        sdir = ws / "services" / f"svc_{i:02d}"
        try:
            cfg = json.loads((sdir / "config.json").read_text())
        except Exception:
            return False
        if "timeout_ms" in cfg or cfg.get("request_timeout_ms") != 1000 + i * 100:
            return False
        htxt = (sdir / "handler.py").read_text()
        if "strict=" in htxt or 'mode="strict"' not in htxt.replace("'", '"') or '"request_timeout_ms"' not in htxt.replace("'", '"'):
            return False
    return True


TASKS = [
    {
        "name": "log_pipeline",
        "prompt": (
            "Analyze all 40 JSONL files in logs/*.jsonl together with config/services.json. "
            "Write report.json with two top-level keys:\n"
            "1) \"services\": object keyed by service name, each containing total_requests (int), "
            "error_count (status >= 500, int), error_rate (error_count / total_requests rounded to 4 decimals), "
            "p95_latency_ms (nearest-rank 95th percentile, int), total_bytes (int), and "
            "sla_violated (bool: error_rate > error_rate_max or p95_latency_ms > p95_max_ms).\n"
            "2) \"top_slowest_endpoints\": array of top 3 objects {\"service_endpoint\": \"<service>:<endpoint>\", "
            "\"mean_latency_ms\": float rounded to 2 decimals} sorted descending by mean_latency_ms, excluding status >= 500.\n"
            "Also write SUMMARY.md listing only the SLA-violating services and their reason."
        ),
        "setup": setup_log_pipeline,
        "check": check_log_pipeline,
    },
    {
        "name": "go_bugfix_feature",
        "prompt": (
            "In internal/ledger/, fix all bugs in currency.go (ConvertCents nearest-half-up precision), "
            "batch.go (reject non-positive amounts with ErrInvalidAmount), and report.go (deterministic sorted SummaryByAccount), "
            "and implement ExportCSV(w io.Writer) error on Ledger (header 'account_id,currency,balance_cents', sorted by AccountID). "
            "Verify everything passes with `go test -race ./...`."
        ),
        "setup": setup_go_bugfix_feature,
        "check": check_go_bugfix_feature,
    },
    {
        "name": "repo_audit_refactor",
        "prompt": (
            "Refactor this Python codebase:\n"
            "1) In shared/validator.py, change validate_payload(data: dict, mode: str = 'strict') -> bool "
            "to accept mode in ('strict', 'lenient') and raise ValueError for any other mode.\n"
            "2) Update all 12 services/svc_*/handler.py to call validate_payload(payload, mode='strict') "
            "and read cfg['request_timeout_ms'] instead of cfg['timeout_ms'].\n"
            "3) Migrate all 12 services/svc_*/config.json from key 'timeout_ms' to 'request_timeout_ms' keeping values.\n"
            "4) Run `python3 -m unittest discover -s tests` and verify all tests pass."
        ),
        "setup": setup_repo_audit_refactor,
        "check": check_repo_audit_refactor,
    },
]


# ---------------------------------------------------------------------------
# Agent Runners
# ---------------------------------------------------------------------------
def run_s0lite(binary: Path, s0home: Path, ws: Path, prompt: str, model: str | None = None) -> dict:
    env = os.environ.copy()
    env["S0LITE_HOME"] = str(s0home)
    stdin_lines = []
    if model:
        if "/" in model:
            prov, mod = model.split("/", 1)
            stdin_lines.append(json.dumps({"command": f"/provider {prov}"}))
            stdin_lines.append(json.dumps({"command": f"/model {mod}"}))
        else:
            stdin_lines.append(json.dumps({"command": f"/model {model}"}))
    stdin_lines.append(json.dumps({"message": prompt}))
    t0 = time.monotonic()
    proc = subprocess.run(
        [str(binary), "--isolated", "pipe"],
        input="\n".join(stdin_lines) + "\n",
        cwd=ws,
        env=env,
        capture_output=True,
        text=True,
        timeout=240,
    )
    elapsed = time.monotonic() - t0
    session_id = None
    tools = 0
    assistant = ""
    done = False
    err = None
    for line in proc.stdout.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except Exception:
            continue
        if "session" in ev:
            session_id = ev["session"]
        if "tool" in ev:
            tools += 1
        if "assistant" in ev:
            assistant = ev["assistant"]
        if ev.get("done"):
            done = True
        if "error" in ev:
            err = ev["error"]

    if model and err is None:
        lines_out = [ln.strip() for ln in (proc.stdout + "\n" + proc.stderr).splitlines()]
        if "/" in model:
            prov, mod = model.split("/", 1)
            if f"Provider: {prov}" not in lines_out or f"Model: {mod}" not in lines_out:
                err = f"model_switch_failed:{model}"
        elif f"Model: {model}" not in lines_out:
            err = f"model_switch_failed:{model}"

    usage = {}
    if session_id:
        mp = s0home / "chats" / session_id / "meta.json"
        if mp.exists():
            usage = json.loads(mp.read_text()).get("usage", {})
    return {
        "ok": done and err is None and proc.returncode == 0,
        "elapsed_s": round(elapsed, 2),
        "tools_or_turns": tools,
        "input_tokens": usage.get("input_tokens", 0),
        "output_tokens": usage.get("output_tokens", 0),
        "cache_read_tokens": usage.get("cache_read_tokens", 0),
        "cache_write_tokens": usage.get("cache_write_tokens", 0),
        "cost_usd": float(usage.get("cost_usd", 0) or 0),
        "assistant": assistant,
        "err": err,
    }


def run_pi(_bin, _s0home, ws: Path, prompt: str, model: str | None = None) -> dict:
    cmd = ["pi", "--mode", "json", "-p", "--no-session", "--no-skills", "--no-context-files"]
    if model:
        cmd.extend(["--model", model])
    cmd.append(prompt)
    t0 = time.monotonic()
    proc = subprocess.run(
        cmd,
        cwd=ws,
        capture_output=True,
        text=True,
        timeout=240,
    )
    elapsed = time.monotonic() - t0
    inp = out = cr = cw = tools = 0
    assistant = ""
    for line in proc.stdout.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except Exception:
            continue
        if ev.get("type") == "tool_execution_start":
            tools += 1
        elif ev.get("type") == "message_end":
            msg = ev.get("message", {})
            if msg.get("role") == "assistant":
                u = msg.get("usage", {})
                inp += u.get("input", 0)
                out += u.get("output", 0)
                cr += u.get("cacheRead", 0)
                cw += u.get("cacheWrite", 0)
                for c in msg.get("content", []):
                    if c.get("type") == "text":
                        assistant += c.get("text", "")
    return {
        "ok": proc.returncode == 0,
        "elapsed_s": round(elapsed, 2),
        "tools_or_turns": tools,
        "input_tokens": inp,
        "output_tokens": out,
        "cache_read_tokens": cr,
        "cache_write_tokens": cw,
        "cost_usd": None,
        "assistant": assistant,
        "err": None if proc.returncode == 0 else f"rc={proc.returncode}",
    }


def run_agy(_bin, _s0home, ws: Path, prompt: str, model: str | None = None) -> dict:
    cmd = ["agy", "--output-format", "json", "--dangerously-skip-permissions"]
    if model:
        cmd.extend(["--model", model])
    cmd.append(f"-p={prompt}")
    t0 = time.monotonic()
    proc = subprocess.run(
        cmd,
        cwd=ws,
        capture_output=True,
        text=True,
        timeout=240,
    )
    elapsed = time.monotonic() - t0
    data = {}
    for line in proc.stdout.splitlines():
        line = line.strip()
        if line.startswith("{") and '"usage"' in line:
            try:
                data = json.loads(line)
                break
            except Exception:
                pass
    u = data.get("usage", {})
    return {
        "ok": proc.returncode == 0 and data.get("status") == "SUCCESS",
        "elapsed_s": round(elapsed, 2),
        "tools_or_turns": data.get("num_turns", 0),
        "input_tokens": u.get("input_tokens", 0),
        "output_tokens": u.get("output_tokens", 0),
        "cache_read_tokens": u.get("cache_read_tokens", 0),
        "cache_write_tokens": 0,
        "cost_usd": None,
        "assistant": data.get("response", ""),
        "err": None if data.get("status") == "SUCCESS" else data.get("status", f"rc={proc.returncode}"),
    }


def run_codex(_bin, _s0home, ws: Path, prompt: str, model: str | None = None) -> dict:
    cmd = ["codex", "exec", "--json", "--skip-git-repo-check", "--sandbox", "workspace-write"]
    if model:
        cmd.extend(["--model", model])
    cmd.append(prompt)
    t0 = time.monotonic()
    proc = subprocess.run(
        cmd,
        cwd=ws,
        capture_output=True,
        text=True,
        timeout=240,
    )
    elapsed = time.monotonic() - t0
    inp = out = cr = cw = turns = 0
    assistant = ""
    for line in proc.stdout.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except Exception:
            continue
        if ev.get("type") == "turn.completed":
            turns += 1
            u = ev.get("usage", {})
            inp += u.get("input_tokens", 0)
            out += u.get("output_tokens", 0)
            cr += u.get("cached_input_tokens", 0)
            cw += u.get("cache_write_input_tokens", 0)
        elif ev.get("type") == "item.completed":
            it = ev.get("item", {})
            if it.get("type") == "agent_message":
                assistant += it.get("text", "")
    return {
        "ok": proc.returncode == 0,
        "elapsed_s": round(elapsed, 2),
        "tools_or_turns": turns,
        "input_tokens": inp,
        "output_tokens": out,
        "cache_read_tokens": cr,
        "cache_write_tokens": cw,
        "cost_usd": None,
        "assistant": assistant,
        "err": None if proc.returncode == 0 else f"rc={proc.returncode}",
    }


def run_claude(_bin, _s0home, ws: Path, prompt: str, model: str | None = None) -> dict:
    cmd = ["claude", "-p", "--output-format", "json", "--dangerously-skip-permissions", "--no-session-persistence"]
    if model:
        cmd.extend(["--model", model])
    cmd.append(prompt)
    t0 = time.monotonic()
    proc = subprocess.run(
        cmd,
        cwd=ws,
        capture_output=True,
        text=True,
        timeout=240,
    )
    elapsed = time.monotonic() - t0
    data = {}
    for line in proc.stdout.splitlines():
        line = line.strip()
        if line.startswith("{") and '"usage"' in line:
            try:
                data = json.loads(line)
                break
            except Exception:
                pass
    u = data.get("usage", {})
    return {
        "ok": proc.returncode == 0 and not data.get("is_error"),
        "elapsed_s": round(elapsed, 2),
        "tools_or_turns": data.get("num_turns", 0),
        "input_tokens": u.get("input_tokens", 0),
        "output_tokens": u.get("output_tokens", 0),
        "cache_read_tokens": u.get("cache_read_input_tokens", 0),
        "cache_write_tokens": u.get("cache_creation_input_tokens", 0),
        "cost_usd": data.get("total_cost_usd"),
        "assistant": data.get("result", ""),
        "err": None if not data.get("is_error") else "claude_error",
    }


def build_s0lite_binaries(tmpdir: Path) -> tuple[Path, Path]:
    wt_before = tmpdir / "wt-before"
    bin_before = tmpdir / "s0lite-before"
    bin_after = tmpdir / "s0lite-after"

    subprocess.run(["git", "worktree", "add", "--detach", str(wt_before), "HEAD"], cwd=REPO_ROOT, check=True)
    try:
        subprocess.run(["go", "build", "-o", str(bin_before), "./cmd/s0lite"], cwd=wt_before, check=True)
    finally:
        subprocess.run(["git", "worktree", "remove", "--force", str(wt_before)], cwd=REPO_ROOT, check=True)

    subprocess.run(["go", "build", "-o", str(bin_after), "./cmd/s0lite"], cwd=REPO_ROOT, check=True)
    return bin_before, bin_after


def render_markdown(rows: list[dict], reps: int, timestamp: str) -> str:
    lines = [
        "# Agent-Token- & Kosten-Benchmark",
        "",
        f"- **Zeitpunkt:** {timestamp}",
        f"- **Ausführungsmodus:** strikt sequentiell (1 Agent nach dem anderen), frische isolierte Workspaces, {reps} Wiederholung(en) je Aufgabe/Agent",
        "- **Aufgaben:**",
        "  1. `log_pipeline`: 40 JSONL-Dateien (4.000 Events) + `config/services.json` auswerten, `report.json` (SLA, p95, Top-3-Endpoints) und `SUMMARY.md` erzeugen",
        "  2. `go_bugfix_feature`: Go-Paket mit 3 Bugs (`currency.go`, `batch.go`, `report.go`) beheben, `ExportCSV` implementieren und `go test -race ./...` bestehen",
        "  3. `repo_audit_refactor`: 12 Python-Services + `shared/validator.py` + 12 JSON-Configs migrieren und `unittest` bestehen",
        "",
        "## Gesamtergebnis je Agent",
        "",
        "| Agent | Pass | Dauer (s) | Input-Tokens | Cache-Read | Cache-Write | Output-Tokens | Kosten ($) |",
        "|---|---:|---:|---:|---:|---:|---:|---:|",
    ]
    base_order = ["s0lite-before", "s0lite-after", "pi", "agy", "codex", "claude"]
    by_agent = defaultdict(list)
    for r in rows:
        by_agent[r["agent"]].append(r)
    agents_order = [a for a in base_order if a in by_agent] + [a for a in by_agent if a not in base_order]

    for ag in agents_order:
        rs = by_agent.get(ag, [])
        if not rs:
            continue
        p = sum(1 for x in rs if x["passed"])
        dur = sum(x["elapsed_s"] for x in rs)
        inp = sum(x["input_tokens"] for x in rs)
        cr = sum(x["cache_read_tokens"] for x in rs)
        cw = sum(x["cache_write_tokens"] for x in rs)
        out = sum(x["output_tokens"] for x in rs)
        costs = [x["cost_usd"] for x in rs if x["cost_usd"] is not None]
        cost_str = f"{sum(costs):.4f}" if len(costs) == len(rs) and costs else "—"
        lines.append(f"| `{ag}` | {p}/{len(rs)} | {dur:.1f} | {inp:,} | {cr:,} | {cw:,} | {out:,} | {cost_str} |")

    lines.extend([
        "",
        "## Aufschlüsselung je Aufgabe (Mittelwerte)",
        "",
        "| Aufgabe | Agent | Pass | Dauer (s) | Tools/Turns | Input | Cache-Read | Cache-Write | Output | Kosten ($) |",
        "|---|---|---:|---:|---:|---:|---:|---:|---:|---:|",
    ])
    by_task_agent = defaultdict(list)
    for r in rows:
        by_task_agent[(r["task"], r["agent"])].append(r)

    for task in [t["name"] for t in TASKS]:
        for ag in agents_order:
            rs = by_task_agent.get((task, ag), [])
            if not rs:
                continue
            n = len(rs)
            p = sum(1 for x in rs if x["passed"])
            dur = sum(x["elapsed_s"] for x in rs) / n
            tt = sum(x["tools_or_turns"] for x in rs) / n
            inp = sum(x["input_tokens"] for x in rs) / n
            cr = sum(x["cache_read_tokens"] for x in rs) / n
            cw = sum(x["cache_write_tokens"] for x in rs) / n
            out = sum(x["output_tokens"] for x in rs) / n
            costs = [x["cost_usd"] for x in rs if x["cost_usd"] is not None]
            cost_str = f"{sum(costs)/n:.4f}" if len(costs) == n and costs else "—"
            lines.append(
                f"| `{task}` | `{ag}` | {p}/{n} | {dur:.1f} | {tt:.1f} | {inp:,.0f} | {cr:,.0f} | {cw:,.0f} | {out:,.0f} | {cost_str} |"
            )

    return "\n".join(lines) + "\n"


KNOWN_AGENTS = {"s0lite-before", "s0lite-after", "s0lite", "pi", "agy", "codex", "claude"}


def validate_out_prefix(out_prefix: str) -> str:
    if not out_prefix or out_prefix in (".", "..") or Path(out_prefix).name != out_prefix or "/" in out_prefix or "\\" in out_prefix:
        raise ValueError("--out-prefix muss ein reiner Dateiname ohne Pfadtrenner sein")
    return out_prefix


def parse_agent_specs(agents_arg: str | None, models_arg: str = "") -> list[tuple[str, str, str | None]]:
    models = [m.strip() for m in models_arg.split(",") if m.strip()]
    specs: list[tuple[str, str, str | None]] = []
    if agents_arg is None:
        if models:
            return [(f"s0lite:{m}", "s0lite-after", m) for m in models]
        return [(a, a, None) for a in ("s0lite-before", "s0lite-after", "pi", "agy", "codex", "claude")]

    for raw in [x.strip() for x in agents_arg.split(",") if x.strip()]:
        if ":" in raw:
            base, mod = raw.split(":", 1)
            if base not in KNOWN_AGENTS or not mod.strip():
                raise ValueError(f"Unbekannte Agent/Modell-Angabe: {raw}")
            runner_key = "s0lite-after" if base == "s0lite" else base
            specs.append((raw, runner_key, mod.strip()))
        else:
            if raw not in KNOWN_AGENTS:
                raise ValueError(f"Unbekannter Agent: {raw}")
            runner_key = "s0lite-after" if raw == "s0lite" else raw
            if models:
                for m in models:
                    specs.append((f"{raw}:{m}", runner_key, m))
            else:
                specs.append((raw, runner_key, None))
    return specs


def main():
    parser = argparse.ArgumentParser(description="Sequentieller Multi-Agent-Benchmark")
    parser.add_argument("--reps", type=int, default=1, help="Wiederholungen je Aufgabe und Agent (Standard: 1)")
    parser.add_argument("--agents", default=None, help="Kommagetrennte Agenten oder agent:modell-Paare (Standard: s0lite-before,s0lite-after,pi,agy,codex,claude)")
    parser.add_argument("--models", default="", help="Kommagetrennte Modelle zur Matrix-Erweiterung ueber ausgewaehlte Agenten (ohne --agents: nur s0lite)")
    parser.add_argument("--tasks", default="log_pipeline,go_bugfix_feature,repo_audit_refactor")
    parser.add_argument("--out-dir", default=str(REPO_ROOT / "docs" / "benchmarks"))
    parser.add_argument("--out-prefix", default="agent-token-benchmark", help="Dateipraefix fuer JSON/Markdown-Bericht")
    args = parser.parse_args()

    try:
        agent_specs = parse_agent_specs(args.agents, args.models)
        validate_out_prefix(args.out_prefix)
    except ValueError as exc:
        parser.error(str(exc))

    selected_tasks = [t for t in TASKS if t["name"] in {x.strip() for x in args.tasks.split(",")}]
    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    with tempfile.TemporaryDirectory(prefix="s0lite-bench-") as tmp:
        tmpdir = Path(tmp)
        s0home = tmpdir / "s0home"
        s0home.mkdir()
        real_cfg = Path.home() / ".s0lite" / "config"
        if real_cfg.exists():
            os.symlink(real_cfg, s0home / "config")

        bin_before = bin_after = None
        needs_before = any(runner_key == "s0lite-before" for _, runner_key, _ in agent_specs)
        needs_after = any(runner_key == "s0lite-after" for _, runner_key, _ in agent_specs)
        if needs_before:
            bin_before, bin_after = build_s0lite_binaries(tmpdir)
        elif needs_after:
            bin_after = tmpdir / "s0lite-after"
            subprocess.run(["go", "build", "-o", str(bin_after), "./cmd/s0lite"], cwd=REPO_ROOT, check=True)

        runner_fns = {
            "s0lite-before": (run_s0lite, bin_before),
            "s0lite-after": (run_s0lite, bin_after),
            "pi": (run_pi, None),
            "agy": (run_agy, None),
            "codex": (run_codex, None),
            "claude": (run_claude, None),
        }

        rows = []
        # Strikt sequentiell: erst ein Agent komplett fertig, dann der naechste
        run_idx = 0
        for ag, runner_key, model_name in agent_specs:
            fn, binary = runner_fns[runner_key]
            safe_ag = ag.replace(":", "_").replace("/", "_")
            for task in selected_tasks:
                for rep in range(1, args.reps + 1):
                    run_idx += 1
                    ws = tmpdir / f"ws_{run_idx:03d}_{safe_ag}_{task['name']}_{rep}"
                    ws.mkdir(parents=True, exist_ok=False)
                    expected = task["setup"](ws)
                    try:
                        res = fn(binary, s0home, ws, task["prompt"], model=model_name)
                    except subprocess.TimeoutExpired:
                        res = {
                            "ok": False,
                            "elapsed_s": 240.0,
                            "tools_or_turns": 0,
                            "input_tokens": 0,
                            "output_tokens": 0,
                            "cache_read_tokens": 0,
                            "cache_write_tokens": 0,
                            "cost_usd": None,
                            "assistant": "",
                            "err": "timeout",
                        }
                    passed = task["check"](ws, expected, res.get("assistant", "")) if res["ok"] else False
                    row = {
                        "agent": ag,
                        "model": model_name,
                        "task": task["name"],
                        "rep": rep,
                        "passed": passed,
                        "elapsed_s": res["elapsed_s"],
                        "tools_or_turns": res["tools_or_turns"],
                        "input_tokens": res["input_tokens"],
                        "output_tokens": res["output_tokens"],
                        "cache_read_tokens": res["cache_read_tokens"],
                        "cache_write_tokens": res["cache_write_tokens"],
                        "cost_usd": res["cost_usd"],
                        "err": res["err"],
                    }
                    rows.append(row)
                    print(json.dumps(row), flush=True)

    ts = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    payload = {"timestamp": ts, "reps": args.reps, "results": rows}
    json_path = out_dir / f"{args.out_prefix}.json"
    md_path = out_dir / f"{args.out_prefix}.md"
    json_path.write_text(json.dumps(payload, indent=2) + "\n")
    md_path.write_text(render_markdown(rows, args.reps, ts))
    print(f"Gespeichert: {json_path} & {md_path}")


if __name__ == "__main__":
    main()
