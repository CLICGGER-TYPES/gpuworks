import unittest
from pathlib import Path

import generate_openapi


class GenerateOpenAPITest(unittest.TestCase):
    def test_parses_zh_and_en_api_reference_consistently(self):
        root = Path(__file__).resolve().parents[1]
        zh_spec = generate_openapi.parse_api_markdown(
            (root / "docs" / "reference" / "api.md").read_text(encoding="utf-8"),
            language="zh",
        )
        en_spec = generate_openapi.parse_api_markdown(
            (root / "docs-en" / "reference" / "api.md").read_text(encoding="utf-8"),
            language="en",
        )
        zh_ops = sum(len(ops) for ops in zh_spec["paths"].values())
        en_ops = sum(len(ops) for ops in en_spec["paths"].values())
        self.assertGreater(zh_ops, 450)
        self.assertGreater(en_ops, 450)
        self.assertIn("/api/v1/auth/login", zh_spec["paths"])
        self.assertIn("post", zh_spec["paths"]["/api/v1/auth/login"])
        self.assertIn("/api/v1/auth/login", en_spec["paths"])
        self.assertIn("/api/v1/deployments/{id}", zh_spec["paths"])
        deploy_get = zh_spec["paths"]["/api/v1/deployments/{id}"]["get"]
        self.assertEqual([p["name"] for p in deploy_get["parameters"]], ["id"])

        kube_create_zh = zh_spec["paths"]["/api/v1/kube/clusters"]["post"]
        self.assertEqual(kube_create_zh["summary"], "创建集群")
        self.assertIn("201", kube_create_zh["responses"])
        self.assertIn("409", kube_create_zh["responses"])
        self.assertIn("\n- ", kube_create_zh["description"])
        self.assertTrue(kube_create_zh["description"].startswith("`POST /api/v1/kube/clusters`"))

        kube_create_en = en_spec["paths"]["/api/v1/kube/clusters"]["post"]
        self.assertEqual(kube_create_en["summary"], "Create a cluster")

        remount_zh = zh_spec["paths"]["/api/v1/storages/{id}/remount"]["post"]
        self.assertEqual(remount_zh["summary"], "在这些节点上用存储现在的选项重新挂载")
        self.assertIn("../../adr/0116-storage-remount-on-demand/", remount_zh["description"])
        self.assertNotIn(".md)", remount_zh["description"])

        # No summary should carry raw syntax chars, unclosed parens, or exceed the cap,
        # no tag should have duplicate summaries, and no description should contain
        # raw `.md` links or bare `#` anchors.
        for spec, limit in ((zh_spec, 44), (en_spec, 74)):
            seen_tag_summaries: set[tuple[str, str]] = set()
            for methods in spec["paths"].values():
                for op in methods.values():
                    self.assertNotIn("{", op["summary"])
                    self.assertNotIn("?", op["summary"])
                    self.assertNotIn("[", op["summary"])
                    self.assertLessEqual(len(op["summary"]), limit)
                    key = (op["tags"][0], op["summary"])
                    self.assertNotIn(key, seen_tag_summaries)
                    seen_tag_summaries.add(key)
                    self.assertNotIn(".md)", op["description"])
                    self.assertNotRegex(op["description"], r"\]\(#")

        removed_net = zh_spec["paths"]["/api/v1/nodes/{uuid}/network"]["get"]
        self.assertTrue(removed_net.get("deprecated"))


if __name__ == "__main__":
    unittest.main()
