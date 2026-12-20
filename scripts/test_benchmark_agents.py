#!/usr/bin/env python3
"""Unit-Tests fuer scripts/benchmark-agents.py."""

import importlib.util
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

SPEC = importlib.util.spec_from_file_location(
    "benchmark_agents",
    Path(__file__).resolve().parent / "benchmark-agents.py",
)
MOD = importlib.util.module_from_spec(SPEC)
assert SPEC.loader is not None
SPEC.loader.exec_module(MOD)


class TestBenchmarkAgents(unittest.TestCase):
    def test_parse_agent_specs_defaults(self):
        specs = MOD.parse_agent_specs(None, "")
        self.assertEqual(
            [s[0] for s in specs],
            ["s0lite-before", "s0lite-after", "pi", "agy", "codex", "claude"],
        )
        self.assertTrue(all(s[2] is None for s in specs))

    def test_parse_agent_specs_models_only(self):
        specs = MOD.parse_agent_specs(None, "gemini-oauth/gemini-4-hydrogen,codex/gpt-6.2-sol")
        self.assertEqual(
            specs,
            [
                ("s0lite:gemini-oauth/gemini-4-hydrogen", "s0lite-after", "gemini-oauth/gemini-4-hydrogen"),
                ("s0lite:codex/gpt-6.2-sol", "s0lite-after", "codex/gpt-6.2-sol"),
            ],
        )

    def test_parse_agent_specs_explicit_pairs_and_matrix(self):
        specs = MOD.parse_agent_specs(
            "s0lite:gemini-oauth/gemini-4-hydrogen,pi:openai/gpt-6.2-sol,agy:gemini-4-neon,codex:gpt-6.2-sol,claude:sonnet",
            "",
        )
        self.assertEqual(
            specs,
            [
                ("s0lite:gemini-oauth/gemini-4-hydrogen", "s0lite-after", "gemini-oauth/gemini-4-hydrogen"),
                ("pi:openai/gpt-6.2-sol", "pi", "openai/gpt-6.2-sol"),
                ("agy:gemini-4-neon", "agy", "gemini-4-neon"),
                ("codex:gpt-6.2-sol", "codex", "gpt-6.2-sol"),
                ("claude:sonnet", "claude", "sonnet"),
            ],
        )

        matrix = MOD.parse_agent_specs("s0lite,pi", "m1,m2")
        self.assertEqual(
            matrix,
            [
                ("s0lite:m1", "s0lite-after", "m1"),
                ("s0lite:m2", "s0lite-after", "m2"),
                ("pi:m1", "pi", "m1"),
                ("pi:m2", "pi", "m2"),
            ],
        )

    def test_parse_agent_specs_invalid(self):
        with self.assertRaises(ValueError):
            MOD.parse_agent_specs("unknown_agent", "")
        with self.assertRaises(ValueError):
            MOD.parse_agent_specs("pi:", "")

    def test_validate_out_prefix(self):
        self.assertEqual(MOD.validate_out_prefix("multi-model-benchmark"), "multi-model-benchmark")
        for bad in ("", ".", "..", "../evil", "dir/file", "dir\\file"):
            with self.assertRaises(ValueError):
                MOD.validate_out_prefix(bad)

    def test_run_s0lite_verifies_provider_and_model(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            s0home = tmp_path / "s0home"
            (s0home / "chats" / "sess1").mkdir(parents=True)
            (s0home / "chats" / "sess1" / "meta.json").write_text(
                json.dumps({"usage": {"input_tokens": 100, "output_tokens": 20, "cache_read_tokens": 50, "cost_usd": 0.01}})
            )

            ok_stdout = "\n".join([
                json.dumps({"session": "sess1"}),
                json.dumps({"assistant": "done"}),
                json.dumps({"done": True}),
            ])
            ok_stderr = "Provider: codex\nModel: gpt-6.2-sol\n"
            with patch("subprocess.run", return_value=subprocess.CompletedProcess(["s0lite"], 0, ok_stdout, ok_stderr)) as mock_run:
                res = MOD.run_s0lite(Path("/bin/s0lite"), s0home, tmp_path, "hi", model="codex/gpt-6.2-sol")
            self.assertTrue(res["ok"])
            self.assertEqual(res["input_tokens"], 100)
            sent_stdin = mock_run.call_args.kwargs["input"]
            self.assertIn("/provider codex", sent_stdin)
            self.assertIn("/model gpt-6.2-sol", sent_stdin)

            bad_stdout = "\n".join([
                json.dumps({"session": "sess1"}),
                "Provider: gemini-oauth",
                json.dumps({"done": True}),
            ])
            with patch("subprocess.run", return_value=subprocess.CompletedProcess(["s0lite"], 0, bad_stdout, "")):
                res_bad = MOD.run_s0lite(Path("/bin/s0lite"), s0home, tmp_path, "hi", model="codex/gpt-6.2-sol")
            self.assertFalse(res_bad["ok"])
            self.assertEqual(res_bad["err"], "model_switch_failed:codex/gpt-6.2-sol")

    def test_external_runners_pass_model_flag(self):
        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp)

            pi_out = "\n".join([
                json.dumps({"type": "tool_execution_start"}),
                json.dumps({"type": "message_end", "message": {"role": "assistant", "content": [{"type": "text", "text": "ok"}], "usage": {"input": 10, "output": 5, "cacheRead": 2, "cacheWrite": 0, "cost": {"total": 0.002}}}}),
            ])
            with patch("subprocess.run", return_value=subprocess.CompletedProcess(["pi"], 0, pi_out, "")) as m:
                res = MOD.run_pi(None, None, ws, "prompt", model="openai/gpt-6.2-sol")
            self.assertTrue(res["ok"])
            self.assertEqual(res["tools_or_turns"], 1)
            self.assertIn("--model", m.call_args.args[0])
            self.assertIn("openai/gpt-6.2-sol", m.call_args.args[0])

            agy_out = json.dumps({"status": "SUCCESS", "num_turns": 2, "response": "ok", "usage": {"input_tokens": 20, "output_tokens": 8, "cache_read_tokens": 5}})
            with patch("subprocess.run", return_value=subprocess.CompletedProcess(["agy"], 0, agy_out, "")) as m:
                res = MOD.run_agy(None, None, ws, "prompt", model="gemini-4-hydrogen")
            self.assertTrue(res["ok"])
            self.assertIn("--model", m.call_args.args[0])
            self.assertIn("gemini-4-hydrogen", m.call_args.args[0])

            codex_out = json.dumps({"type": "turn.completed", "usage": {"input_tokens": 30, "output_tokens": 7, "cached_input_tokens": 10, "cache_write_input_tokens": 0}})
            with patch("subprocess.run", return_value=subprocess.CompletedProcess(["codex"], 0, codex_out, "")) as m:
                res = MOD.run_codex(None, None, ws, "prompt", model="gpt-6.2-sol")
            self.assertTrue(res["ok"])
            self.assertIn("--model", m.call_args.args[0])
            self.assertIn("gpt-6.2-sol", m.call_args.args[0])

            claude_out = json.dumps({"is_error": False, "num_turns": 3, "total_cost_usd": 0.12, "result": "ok", "usage": {"input_tokens": 40, "output_tokens": 9, "cache_read_input_tokens": 15, "cache_creation_input_tokens": 50}})
            with patch("subprocess.run", return_value=subprocess.CompletedProcess(["claude"], 0, claude_out, "")) as m:
                res = MOD.run_claude(None, None, ws, "prompt", model="sonnet")
            self.assertTrue(res["ok"])
            self.assertIn("--model", m.call_args.args[0])
            self.assertIn("sonnet", m.call_args.args[0])

    def test_render_markdown(self):
        rows = [
            {
                "agent": "s0lite:gemini-oauth/gemini-4-hydrogen",
                "model": "gemini-oauth/gemini-4-hydrogen",
                "task": "log_pipeline",
                "rep": 1,
                "passed": True,
                "elapsed_s": 20.0,
                "tools_or_turns": 4,
                "input_tokens": 1000,
                "output_tokens": 200,
                "cache_read_tokens": 500,
                "cache_write_tokens": 0,
                "cost_usd": 0.05,
                "err": None,
            }
        ]
        md = MOD.render_markdown(rows, 1, "2026-12-20T12:00:00Z")
        self.assertIn("`s0lite:gemini-oauth/gemini-4-hydrogen`", md)
        self.assertIn("`log_pipeline`", md)
        self.assertIn("0.0500", md)


if __name__ == "__main__":
    unittest.main()
