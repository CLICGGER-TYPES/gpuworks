#!/usr/bin/env python3
"""Offline tests of gpuworks_adapter.py: the arguments the template passes become
the pack builder call, the server's config JSON and the engine arguments.

    python3 -B build/maya-runner/test_adapter.py
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
import gpuworks_adapter as A  # noqa: E402


def write(path: Path, data: bytes = b"x") -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    return path


class FakeRoot:
    """A release tree with the files the adapter hashes and the shipped expert profile."""

    def __init__(self, tmp: Path, layers=43, experts=256):
        self.root = tmp / "opt-maya"
        write(self.root / "tools/ds4/pack_gguf.py", b"# packer v1")
        write(self.root / "tools/ds4/chat_template.jinja", b"{{ x }}")
        write(self.root / "serve/server.py")
        write(self.root / "data/expert-profile-ds4.bin", b"\0" * (layers * experts * 4))


def make_model(tmp: Path, drafter=True, vision=True, quant="Maya-XS") -> Path:
    model = tmp / "model"
    for i in range(1, 6):
        write(model / quant / f"DeepSeek-V4.1-Flash-1214-Maya-XS-IQ1_S-0000{i}-of-00005.gguf", b"g" * i)
    if drafter:
        write(model / "dspark/dspark-xs2.json", b"{}")
        write(model / "dspark/dspark-xs2.bin", b"d")
    if vision:
        write(model / "vision/vision.json", b"{}")
        write(model / "vision/vision.bin", b"v")
    return model


class Runner:
    """Stands in for pack_gguf.py: fails on demand, else writes a complete pack."""

    def __init__(self, returncode=0, write_pack=True, layers=43, experts=256):
        self.calls, self.returncode, self.write_pack = [], returncode, write_pack
        self.layers, self.experts = layers, experts

    def __call__(self, cmd, cwd=None):
        self.calls.append(cmd)
        if self.returncode == 0 and self.write_pack:
            out = Path(cmd[cmd.index("--out") + 1])
            write(out / "ds4.txt", f"num_hidden_layers {self.layers}\nn_routed_experts {self.experts}\n".encode())
            for f in ("tensors.txt", "engram.bin", "tokenizer/vocab.json", "tokenizer/chat_template.jinja"):
                write(out / f)
        return subprocess.CompletedProcess(cmd, self.returncode)


def argv(model: Path, *extra: str) -> list:
    return ["--model", str(model), "--host", "0.0.0.0", "--port", "30000", "--served-model-name", "DeepSeek-V4.1-Flash-1214",
            *extra]


class AdapterTest(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmp.name)
        self.addCleanup(self._tmp.cleanup)
        quiet, A.say = A.say, lambda message: None
        self.addCleanup(setattr, A, "say", quiet)
        self.root = FakeRoot(self.tmp).root
        self.state = self.tmp / "state"
        self.env = {"CUDA_VISIBLE_DEVICES": "0", "PATH": "/usr/bin"}

    def prepare(self, args, runner=None, env=None, quota=None):
        runner = runner or Runner()
        cmd, child = A.prepare(args + ["--state-dir", str(self.state)], env or self.env, root=self.root, run=runner,
                               cpu_quota=lambda: quota, cpus=lambda: 208)
        cfg_path = Path(cmd[cmd.index("--config") + 1])
        return cmd, child, json.loads(cfg_path.read_text()), runner

    def test_config_for_one_card(self):
        model = make_model(self.tmp)
        cmd, env, cfg, runner = self.prepare(argv(model, "--max-context", "32768", "--dspark", "on", "--parallel", "2"))
        self.assertNotIn("gpu", cfg)                      # a gpu key would override CUDA_VISIBLE_DEVICES
        self.assertEqual(cfg["model_name"], "DeepSeek-V4.1-Flash-1214")
        self.assertEqual(cfg["exe"], str(self.root / "build/maya-ds4"))
        self.assertEqual(cfg["cwd"], str(self.root))
        self.assertEqual((cfg["host"], cfg["port"]), ("0.0.0.0", 30000))
        pack = Path(cfg["args"][cfg["args"].index("--pack") + 1])
        self.assertEqual(cfg["tokenizer"], str(pack / "tokenizer"))
        self.assertEqual(cfg["args"], ["--pack", str(pack), "--max-context", "32768", "--tp", "1", "--threads", "on",
                                       "--dspark", "on", "--parallel", "2"])
        self.assertEqual(cfg["sampling"], {"temperature": 0.6, "top_p": 0.95, "top_k": 20, "min_p": 0.0})
        self.assertEqual(cfg["reasoning_effort"], "high")
        self.assertNotIn("api_key", cfg)
        self.assertEqual(cmd[1:], [str(self.root / "serve/server.py"), "--engine", "maya", "--config", cmd[5],
                                   "--host", "0.0.0.0", "--port", "30000"])
        self.assertEqual(env["MAYA_SERVER_LOG"], "0")

    def test_pack_call_names_drafter_and_vision(self):
        model = make_model(self.tmp)
        *_, runner = self.prepare(argv(model))
        (call,) = runner.calls
        self.assertEqual(call[call.index("--model") + 1], str(model / "Maya-XS"))
        self.assertEqual(call[call.index("--vision") + 1], str(model / "vision"))
        self.assertEqual(call[call.index("--drafter") + 1], str(model / "dspark/dspark-xs2.json"))

    def test_defaults_without_optional_parts(self):
        model = make_model(self.tmp, drafter=False, vision=False)
        _, _, cfg, runner = self.prepare(argv(model, "--dspark", "on"))   # no drafter: never asks the engine for one
        (call,) = runner.calls
        self.assertNotIn("--vision", call)
        self.assertNotIn("--drafter", call)
        args = cfg["args"]
        self.assertEqual(args[args.index("--dspark") + 1], "none")
        self.assertEqual(args[args.index("--vision") + 1], "off")
        self.assertEqual(args[args.index("--max-context") + 1], "16384")

    def test_vision_switch_and_dspark_off(self):
        model = make_model(self.tmp)
        *_, cfg, _ = self.prepare(argv(model, "--vision", "off", "--dspark", "off"))
        args = cfg["args"]
        self.assertEqual(args[args.index("--vision") + 1], "off")
        self.assertEqual(args[args.index("--dspark") + 1], "none")
        *_, cfg, _ = self.prepare(argv(model))
        self.assertNotIn("--vision", cfg["args"])          # on by default when the model has a tower

    def test_vision_on_without_tower_is_refused(self):
        model = make_model(self.tmp, vision=False)
        with self.assertRaisesRegex(SystemExit, "no vision"):
            self.prepare(argv(model, "--vision", "on"))

    def test_bad_values_are_refused(self):
        model = make_model(self.tmp)
        for extra, pattern in ((["--parallel", "9"], "1 to 8"), (["--parallel", "0"], "1 to 8"),
                               (["--dspark", "maybe"], "on or off"), (["--max-context", "0"], "positive")):
            with self.subTest(extra=extra), self.assertRaisesRegex(SystemExit, pattern):
                self.prepare(argv(model, *extra))

    def test_engine_arguments_pass_through_and_override(self):
        model = make_model(self.tmp)
        *_, cfg, _ = self.prepare(argv(model, "--vram-experts", "0.5", "--tp", "2", "--ssd-cache=auto",
                                       "--context", "4096", "--gpus", "0,1", "--cpu-threads", "8"))
        args = cfg["args"]
        self.assertEqual(args[args.index("--max-context") + 1], "4096")        # alias of --max-context
        self.assertEqual(args[args.index("--tp") + 1], "2")                    # replaces the adapter's, in place
        self.assertEqual(args.count("--tp"), 1)
        self.assertEqual(args[args.index("--vram-experts") + 1], "0.5")
        self.assertEqual(args[args.index("--ssd-cache") + 1], "auto")
        self.assertEqual(args[args.index("--cpu-threads") + 1], "8")
        self.assertNotIn("--gpus", args)

    def test_stray_value_is_an_error(self):
        model = make_model(self.tmp)
        with self.assertRaisesRegex(SystemExit, "unexpected argument"):
            A.flag_groups(["value-without-flag"])
        self.assertEqual(A.flag_groups(["--a", "1", "2", "--b"]), [("--a", ["1", "2"]), ("--b", [])])
        self.assertIsNotNone(model)

    def test_served_name_keeps_1214_selectable(self):
        self.assertEqual(A.served_name("DeepSeek-V4.1-Flash-1214"), "DeepSeek-V4.1-Flash-1214")
        self.assertEqual(A.served_name("my-1214"), "my-1214")
        self.assertEqual(A.served_name("chat"), "deepseek-v4.1-flash-1214")
        self.assertEqual(A.served_name(""), "deepseek-v4.1-flash-1214")

    def test_gpu_count_decides_threads(self):
        model = make_model(self.tmp)
        env = {"CUDA_VISIBLE_DEVICES": "0,1"}
        *_, cfg, _ = self.prepare(argv(model), env=env)
        self.assertNotIn("--threads", cfg["args"])
        self.assertEqual(A.visible_gpu_count({"CUDA_VISIBLE_DEVICES": "GPU-aaa,GPU-bbb,GPU-ccc"}), 3)
        self.assertEqual(A.visible_gpu_count({}, smi=lambda: "GPU 0: RTX 5090 (UUID: x)\nGPU 1: RTX 5090 (UUID: y)\n"), 2)
        self.assertEqual(A.visible_gpu_count({"CUDA_VISIBLE_DEVICES": "all"}, smi=lambda: "GPU 0: a\n"), 1)
        self.assertEqual(A.visible_gpu_count({}, smi=lambda: ""), 1)          # no nvidia-smi: assume one

    def test_cpu_quota_sets_threads(self):
        model = make_model(self.tmp)
        _, child, cfg, _ = self.prepare(argv(model, "--parallel", "4"), quota=24.0)
        self.assertEqual(cfg["args"][-4:], ["--parallel", "4", "--cpu-threads", "24"])
        self.assertEqual(child["MAYA_DS4_STREAM"], "0")
        _, child, cfg, _ = self.prepare(argv(model, "--cpu-threads", "12"), quota=24.0,   # the user's value wins
                                        env={**self.env, "MAYA_DS4_STREAM": "1"})
        self.assertEqual(cfg["args"].count("--cpu-threads"), 1)
        self.assertEqual(cfg["args"][cfg["args"].index("--cpu-threads") + 1], "12")
        self.assertEqual(child["MAYA_DS4_STREAM"], "1")                             # the container's setting wins
        for quota in (None, 104.0, 208.0, 400.0):                                  # no quota, or half the CPUs or more
            _, child, cfg, _ = self.prepare(argv(model), quota=quota)
            self.assertNotIn("--cpu-threads", cfg["args"])
            self.assertNotIn("MAYA_DS4_STREAM", child)
        self.assertEqual(A.quota_threads(0.5, 8), 1)
        self.assertIsNone(A.quota_threads(46.0, 48))                               # 2x3090 Vast box: engine's choice
        self.assertEqual(A.quota_threads(23.9, 208), 23)

    def test_cgroup_cpu_quota_files(self):
        v2 = self.tmp / "v2"
        write(v2 / "cpu.max", b"2400000 100000\n")
        self.assertEqual(A.cgroup_cpu_quota(v2), 24.0)
        write(v2 / "cpu.max", b"max 100000\n")
        self.assertIsNone(A.cgroup_cpu_quota(v2))
        v1 = self.tmp / "v1"
        write(v1 / "cpu" / "cpu.cfs_quota_us", b"1200000\n")
        write(v1 / "cpu" / "cpu.cfs_period_us", b"100000\n")
        self.assertEqual(A.cgroup_cpu_quota(v1), 12.0)
        write(v1 / "cpu" / "cpu.cfs_quota_us", b"-1\n")
        self.assertIsNone(A.cgroup_cpu_quota(v1))
        write(v1 / "cpu" / "cpu.cfs_quota_us", b"garbage\n")
        self.assertIsNone(A.cgroup_cpu_quota(v1))
        self.assertIsNone(A.cgroup_cpu_quota(self.tmp / "none"))

    def test_api_key_and_env(self):
        model = make_model(self.tmp)
        _, env, cfg, _ = self.prepare(argv(model, "--api-key", "k"), env={**self.env, "MAYA_API_KEY": "stale"})
        self.assertEqual(cfg["api_key"], "k")
        _, env, cfg, _ = self.prepare(argv(model), env={**self.env, "MAYA_API_KEY": "stale"})
        self.assertNotIn("MAYA_API_KEY", env)      # the platform's probes send no key
        self.assertNotIn("api_key", cfg)

    def test_pack_is_reused_until_a_file_changes(self):
        model = make_model(self.tmp)
        *_, runner = self.prepare(argv(model))
        self.assertEqual(len(runner.calls), 1)
        *_, runner2 = self.prepare(argv(model), runner=Runner())
        self.assertEqual(runner2.calls, [])                                    # same files: reused
        pack = next(self.state.glob("*/maya-ds4"))
        write(pack / "lane-times.txt", b"learned")                             # engine state stays while the pack is valid
        *_, runner3 = self.prepare(argv(model, "--max-context", "8192"), runner=Runner())
        self.assertEqual(runner3.calls, [])
        self.assertTrue((pack / "lane-times.txt").exists())
        write(model / "Maya-XS/DeepSeek-V4.1-Flash-1214-Maya-XS-IQ1_S-00002-of-00005.gguf", b"changed-size")
        *_, runner4 = self.prepare(argv(model), runner=Runner())
        self.assertEqual(len(runner4.calls), 1)                                # a changed shard: indexed again
        self.assertFalse((pack / "lane-times.txt").exists())

    def test_pack_rebuilt_when_drafter_arrives_or_tool_changes(self):
        model = make_model(self.tmp, drafter=False)
        self.prepare(argv(model))
        write(model / "dspark/dspark-xs2.json", b"{}")
        write(model / "dspark/dspark-xs2.bin", b"d")
        *_, runner = self.prepare(argv(model), runner=Runner())
        self.assertEqual(len(runner.calls), 1)
        write(self.root / "tools/ds4/pack_gguf.py", b"# packer v2")
        *_, runner = self.prepare(argv(model), runner=Runner())
        self.assertEqual(len(runner.calls), 1)

    def test_incomplete_pack_is_rebuilt(self):
        model = make_model(self.tmp)
        self.prepare(argv(model))
        pack = next(self.state.glob("*/maya-ds4"))
        (pack / "engram.bin").unlink()
        *_, runner = self.prepare(argv(model), runner=Runner())
        self.assertEqual(len(runner.calls), 1)

    def test_pack_builder_failures_stop_the_start(self):
        model = make_model(self.tmp)
        with self.assertRaisesRegex(SystemExit, "pack builder failed"):
            self.prepare(argv(model), runner=Runner(returncode=3))
        with self.assertRaisesRegex(SystemExit, "complete pack"):
            self.prepare(argv(model), runner=Runner(write_pack=False))
        self.assertFalse(list(self.state.glob("*/maya-ds4/" + A.STAMP)))      # no stamp: nothing is reused

    def test_expert_profile_seeded_only_for_matching_geometry(self):
        model = make_model(self.tmp)
        self.prepare(argv(model))
        pack = next(self.state.glob("*/maya-ds4"))
        self.assertTrue((pack / "expert-profile.bin").exists())
        other = self.tmp / "other"
        make_model(other)
        with tempfile.TemporaryDirectory() as t:
            state2 = Path(t)
            cmd, *_ = A.prepare(argv(other / "model") + ["--state-dir", str(state2)], self.env, root=self.root,
                                run=Runner(layers=61))
            self.assertFalse(list(state2.glob("*/maya-ds4/expert-profile.bin")))

    def test_layout_errors(self):
        with self.assertRaisesRegex(SystemExit, "does not exist"):
            A.find_layout(self.tmp / "missing")
        empty = self.tmp / "empty"
        empty.mkdir()
        with self.assertRaisesRegex(SystemExit, "no .gguf"):
            A.find_layout(empty)
        two = make_model(self.tmp / "two")
        write(two / "Maya-S/a-00001-of-00004.gguf")
        # a partial second quant (the HF repo's Maya-S) is skipped: the complete one is used
        self.assertEqual(A.find_layout(two).gguf_dir.name, "Maya-XS")
        with self.assertRaisesRegex(SystemExit, "missing GGUF shards"):
            A.find_layout(two, "Maya-S")
        with self.assertRaisesRegex(SystemExit, "--quant Maya-M"):
            A.find_layout(two, "Maya-M")
        for i in range(2, 5):
            write(two / f"Maya-S/a-0000{i}-of-00004.gguf")
        with self.assertRaisesRegex(SystemExit, "more than one quant"):
            A.find_layout(two)
        self.assertEqual(A.find_layout(two, "Maya-S").gguf_dir.name, "Maya-S")
        with self.assertRaisesRegex(SystemExit, "--model"):
            A.prepare(["--host", "0.0.0.0"], self.env, root=self.root)

    def test_flat_quant_folder(self):
        flat = self.tmp / "flat"
        write(flat / "a-00001-of-00001.gguf")
        lay = A.find_layout(flat)
        self.assertEqual(lay.gguf_dir, flat)
        self.assertIsNone(lay.drafter)
        self.assertIsNone(lay.vision)

    def test_state_is_per_model_path(self):
        a = A.state_paths(self.state, self.tmp / "m1" / "model")
        b = A.state_paths(self.state, self.tmp / "m2" / "model")
        self.assertNotEqual(a[0], b[0])
        self.assertEqual(a[0].name, "maya-ds4")

    def test_entrypoint_script_runs_the_adapter(self):
        script = Path(__file__).resolve().parent / "gpuworks-entrypoint.sh"
        self.assertTrue(os.access(script, os.X_OK))
        done = subprocess.run(["sh", str(script), "--model"], capture_output=True, text=True,
                              env={"PATH": os.environ["PATH"], "GPUWORKS_MAYA_HOME": str(script.parent)})
        self.assertNotEqual(done.returncode, 0)    # argparse: --model needs a value; it ran the adapter


if __name__ == "__main__":
    unittest.main()
