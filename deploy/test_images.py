import re
import tomllib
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

    def test_manual_publish_is_limited_to_main(self):
        workflow = (ROOT / ".github/workflows/publish-images.yml").read_text()

        self.assertRegex(
            workflow,
            r"(?m)^    if: github\.ref == 'refs/heads/main'$",
        )

    def test_deploy_configs_use_local_or_digest_pinned_runner_image(self):
        for name in ("hive.toml.school", "hive.toml.reef"):
            config = tomllib.loads((ROOT / "deploy" / name).read_text())
            image = config["sandbox"]["image"]
            self.assertRegex(
                image,
                r"^(?:localhost/hive-lite-runner:poc|"
                r"ghcr\.io/tuna-os/hive-lite-runner@sha256:[0-9a-f]{64})$",
            )

    def test_daemon_data_directory_is_writable_by_runtime_user(self):
        containerfile = (ROOT / "deploy/Containerfile.daemon").read_text()

        self.assertRegex(containerfile, r"(?m)^RUN .*chown .* /data")
        self.assertRegex(containerfile, r"(?m)^USER 10001:10001")

    def test_handoff_keeps_runner_rollback_note(self):
        handoff = (ROOT / "HANDOFF.md").read_text()

        self.assertIn("localhost/hive-lite-runner:fedora-prev", handoff)

    def test_deploy_docs_explain_digest_pinning(self):
        docs = (ROOT / "deploy/IMAGES.md").read_text()
        self.assertIn("testing", docs)
        self.assertIn("image@sha256:", docs)
        self.assertIn("Deployment", docs)


if __name__ == "__main__":
    unittest.main()
