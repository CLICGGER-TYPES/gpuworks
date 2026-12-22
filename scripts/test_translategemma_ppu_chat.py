"""Exercise both PPU launch scripts with normalized vLLM chat messages."""

import hashlib
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

MODELS = (Path(__file__).resolve().parents[1] / "internal/server/inferencecatalog/seed"
          / "catalog/models/google")
# Both pinned releases ship the same tokenizer template. Keep weights and
# model-licensed files out of the repository.
NATIVE_SHA256 = "5e85514635b80a62b64c9982810bfdfbdd482be9a59ed12c25ded2bf3aabddaf"


def native_template(root, model_id):
    path = Path(root) / model_id / "chat_template.jinja"
    data = path.read_bytes()
    if hashlib.sha256(data).hexdigest() != NATIVE_SHA256:
        raise ValueError(f"{path} differs from the pinned TranslateGemma template")
    return data.decode("utf-8")


def raise_exception(message):
    raise ValueError(message)


def user(text, **languages):
    return {"role": "user", "content": [dict(type="text", text=text, **languages)]}


class TranslateGemmaPPUChatTest(unittest.TestCase):
    def test_generated_prompt_matches_native_languages_per_turn(self):
        model_root = os.environ.get("TRANSLATEGEMMA_MODEL_ROOT")
        if not model_root:
            reason = "set TRANSLATEGEMMA_MODEL_ROOT to the pinned native TranslateGemma templates"
            if os.environ.get("GPUWORKS_TEST_STRICT") == "1":
                self.fail(reason)
            self.skipTest(reason)

        from jinja2 import StrictUndefined
        from jinja2.sandbox import ImmutableSandboxedEnvironment
        import yaml

        env = ImmutableSandboxedEnvironment(undefined=StrictUndefined, trim_blocks=True, lstrip_blocks=True, extensions=["jinja2.ext.loopcontrols"])
        env.globals["raise_exception"] = raise_exception
        spanish = dict(source_lang_code="en", target_lang_code="es")
        french = dict(source_lang_code="en", target_lang_code="fr")
        for size in ("4b", "27b"):
            model_id = f"translategemma-{size}-it"
            config = yaml.safe_load((MODELS / model_id / "model.yaml").read_text(encoding="utf-8"))
            spec = next(spec for spec in config["specs"] if spec["gpus"]["vendor"] == "ppu")
            with self.subTest(model=model_id), tempfile.TemporaryDirectory() as tmp:
                model = Path(tmp)
                original = native_template(model_root, model_id)
                (model / "chat_template.jinja").write_text(original, encoding="utf-8")
                generated = model / "generated.jinja"
                executable, flag, script, _, _ = spec["pre_start_argv"]
                subprocess.run([executable, flag, script, model, generated], check=True, timeout=10)
                adapted = env.from_string(generated.read_text(encoding="utf-8"))
                native = env.from_string(original)
                context = dict(bos_token="<bos>", add_generation_prompt=True)

                self.assertEqual(adapted.render(messages=[user("Hello")], **context),
                                 native.render(messages=[user("Hello", **spanish)], **context))
                self.assertEqual(adapted.render(messages=[user("Hello")], **context, **french),
                                 native.render(messages=[user("Hello", **french)], **context))
                messages = [user("Hello"), {"role": "assistant", "content": [{"type": "text", "text": "Hola"}]},
                            user("Good morning")]
                expected = [user("Hello", **spanish), {"role": "assistant", "content": "Hola"},
                            user("Good morning", **french)]
                self.assertEqual(adapted.render(messages=messages, translation_languages=[spanish, french],
                                                **context, **french),
                                 native.render(messages=expected, **context))
                self.assertEqual(adapted.render(messages=expected, **context, **french),
                                 native.render(messages=expected, **context))
                image = {"type": "image"}
                rendered = adapted.render(messages=[{"role": "user", "content": [image]}], **context)
                self.assertIn("<start_of_image>", rendered)
                self.assertEqual(rendered, native.render(messages=[
                    {"role": "user", "content": [dict(image, **spanish)]}], **context))
                with self.assertRaisesRegex(ValueError, "one language pair per user message"):
                    adapted.render(messages=messages, translation_languages=[french], **context)
                with self.assertRaisesRegex(ValueError, "needs source_lang_code and target_lang_code"):
                    adapted.render(messages=messages, translation_languages=[spanish, {}], **context)


if __name__ == "__main__":
    unittest.main()
