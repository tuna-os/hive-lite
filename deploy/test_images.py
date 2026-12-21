import re
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]


class PublishedImagesTest(unittest.TestCase):
    def test_main_workflow_publishes_and_verifies_both_images(self):
        workflow = (ROOT / ".github/workflows/publish-images.yml").read_text()

        self.assertRegex(workflow, r"push:\s*\n\s+branches:\s*\[main\]")
        self.assertIn("packages: write", workflow)
        for image, containerfile in (
            ("hive-lite", "deploy/Containerfile.daemon"),
            ("hive-lite-runner", "deploy/Containerfile.runner"),
        ):
            with self.subTest(image=image):
                self.assertIn(f"ghcr.io/tuna-os/{image}", workflow)
                self.assertIn(containerfile, workflow)
                self.assertIn("imagetools inspect", workflow)
                self.assertIn("^sha256:[0-9a-f]{64}$", workflow)

    def test_deploy_configs_use_published_runner_image(self):
        for name in ("hive.toml.school", "hive.toml.reef"):
            config = (ROOT / "deploy" / name).read_text()
            self.assertRegex(
                config,
                r'image\s*=\s*"ghcr\.io/tuna-os/hive-lite-runner:testing"',
            )

    def test_deploy_docs_explain_digest_pinning(self):
        docs = (ROOT / "deploy/IMAGES.md").read_text()
        self.assertIn("testing", docs)
        self.assertIn("sha256:", docs)
        self.assertIn("Deployment", docs)


if __name__ == "__main__":
    unittest.main()
