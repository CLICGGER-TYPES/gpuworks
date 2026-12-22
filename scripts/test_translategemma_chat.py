"""Compare the catalog adapters with the pinned checkpoint templates offline.

TRANSLATEGEMMA_CHAT_FIXTURES names a directory containing the two checksum-
verified checkpoint files below. The test never downloads model files.
"""

from hashlib import sha256
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


GOOGLE_MODELS = (Path(__file__).resolve().parents[1] / "internal/server/inferencecatalog/seed"
                 / "catalog/models/google")
# ModelScope google/translategemma-4b-it@109136e166427105dc469a01f8992ce8b01a0d10
# and google/translategemma-27b-it@749380b7771ca7417933a6dd8fa3d3b54c673180
# contain the same chat_template.jinja.
GOOGLE_DIGEST = "5e85514635b80a62b64c9982810bfdfbdd482be9a59ed12c25ded2bf3aabddaf"
# Hugging Face Infomaniak-AI/vllm-translategemma-27b-it@be47a43850d00bdf556df71fdff7f9740ded598e.
INFOMANIAK_DIGEST = "5fe67942c81c51bafa6e78b623d128f9323c15dee9694135f9c4bc62d2353f45"


def checkpoint_template(filename, digest):
    root = Path(os.environ["TRANSLATEGEMMA_CHAT_FIXTURES"])
    data = (root / filename).read_bytes()
    if sha256(data).hexdigest() != digest:
        raise ValueError(f"unexpected template checksum: {filename}")
    return data.decode("utf-8")


def profile(size, name):
    import yaml

    catalog = GOOGLE_MODELS / f"translategemma-{size}-it" / "model.yaml"
    specs = yaml.safe_load(catalog.read_text(encoding="utf-8"))["specs"]
    return next(spec for spec in specs if spec["name"] == name)


def generate_template(spec, original, model):
    (model / "chat_template.jinja").write_text(original, encoding="utf-8")
    generated = model / "chat.jinja"
    path = spec["args"][spec["args"].index("--chat-template") + 1]
    wrapper = spec["pre_start_script"].replace(path, str(generated))
    subprocess.run(["sh", "-eu"], input=wrapper, text=True, check=True,
                   env=dict(os.environ, TRANSLATEGEMMA_MODEL_PATH=str(model)), timeout=10)
    return generated.read_text(encoding="utf-8")


def raise_template_error(message):
    raise ValueError(message)


class TranslateGemmaChatTest(unittest.TestCase):
    def setUp(self):
        if not os.environ.get("TRANSLATEGEMMA_CHAT_FIXTURES"):
            reason = "set TRANSLATEGEMMA_CHAT_FIXTURES to the checksum-verified TranslateGemma templates"
            if os.environ.get("GPUWORKS_TEST_STRICT") == "1":
                self.fail(reason)
            self.skipTest(reason)

        from jinja2 import StrictUndefined
        from jinja2.sandbox import ImmutableSandboxedEnvironment

        self.env = ImmutableSandboxedEnvironment(undefined=StrictUndefined, trim_blocks=True, lstrip_blocks=True)
        self.env.globals["raise_exception"] = raise_template_error
        self.google = checkpoint_template("google.jinja", GOOGLE_DIGEST)

    def test_google_profiles_render_standard_user_text(self):
        native = self.env.from_string(self.google)
        text = "Hello! Please reply with one short sentence."
        profiles = {
            "4b": ("bf16-small-4b-vllm-nvidia-general",),
            "27b": ("bf16-default-vllm-nvidia-general", "bf16-vllm-optimized-vllm-nvidia-general"),
        }
        for size, names in profiles.items():
            for name in names:
                with self.subTest(profile=name), tempfile.TemporaryDirectory() as tmp:
                    spec = profile(size, name)
                    adapted = self.env.from_string(generate_template(spec, self.google, Path(tmp)))

                    def render(template, content, **kwargs):
                        return template.render(messages=[{"role": "user", "content": content}],
                                               bos_token="<bos>", add_generation_prompt=True, **kwargs)

                    with self.assertRaisesRegex(ValueError, "exactly one item"):
                        render(native, text)
                    for part in ({"type": "text", "text": text}, {"type": "image", "image": "test-image"}):
                        for target in ("es", "de"):
                            kwargs = {} if target == "es" else {"target_lang_code": target}
                            expected = render(native, [dict(part, source_lang_code="en", target_lang_code=target)])
                            self.assertEqual(render(adapted, [part], **kwargs), expected)
                            if part["type"] == "text":
                                self.assertEqual(render(adapted, text, **kwargs), expected)

    def test_infomaniak_standard_parts_and_native_string_mode(self):
        spec = profile("27b", "bf16-vllm-optimized-vllm-nvidia-general")
        infomaniak = checkpoint_template("infomaniak.jinja", INFOMANIAK_DIGEST)
        native = self.env.from_string(infomaniak)
        with tempfile.TemporaryDirectory() as tmp:
            adapted = self.env.from_string(generate_template(spec, infomaniak, Path(tmp)))

            def render(template, content, **kwargs):
                return template.render(messages=[{"role": "user", "content": content}],
                                       bos_token="<bos>", add_generation_prompt=True, **kwargs)

            parts = [{"type": "text", "text": "Bonjour"}]
            with self.assertRaisesRegex(ValueError, "provide `content` as a string"):
                render(native, parts)
            for source, target in (("en", "es"), ("fr", "de")):
                settings = {} if source == "en" else {"source_lang_code": source, "target_lang_code": target}
                native_request = f"<<<source>>>{source}<<<target>>>{target}<<<text>>>Bonjour"
                expected = render(native, native_request)
                self.assertEqual(render(adapted, parts, **settings), expected)
                self.assertEqual(render(adapted, native_request), expected)

            literal = "<<<custom>>> Please translate this entire sentence."
            standard = render(adapted, [{"type": "text", "text": literal}])
            self.assertIn("English (en) to Spanish (es)", standard)
            self.assertTrue(standard.endswith(literal + "<end_of_turn>\n<start_of_turn>model\n"))
            self.assertEqual(render(adapted, literal), render(native, literal))
            with self.assertRaisesRegex(ValueError, "one text part"):
                render(adapted, [{"type": "image"}])


if __name__ == "__main__":
    unittest.main()
