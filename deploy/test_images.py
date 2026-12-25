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

    def test_publish_permissions_are_scoped_and_serialized(self):
        workflow = (ROOT / ".github/workflows/publish-images.yml").read_text()

        self.assertRegex(workflow, r"(?m)^permissions:\n  contents: read$")
        self.assertRegex(
            workflow,
            r"(?m)^  publish:\n(?:(?!^  [a-z]).*\n)*?    permissions:\n"
            r"      contents: read\n      packages: write$",
        )
        self.assertRegex(
            workflow,
            r"(?m)^  publish:\n(?:(?!^  [a-z]).*\n)*?    concurrency:\n"
            r"      group: publish-images\n"
            r"      cancel-in-progress: false$",
        )
        self.assertNotRegex(workflow, r"(?m)^concurrency:")

    def test_pull_requests_build_both_images_without_publishing(self):
        workflow = (ROOT / ".github/workflows/publish-images.yml").read_text()

        self.assertRegex(workflow, r"(?m)^  pull_request:$")
        for containerfile in (
            "deploy/Containerfile.daemon",
            "deploy/Containerfile.runner",
        ):
            with self.subTest(containerfile=containerfile):
                self.assertIn(containerfile, workflow)
        build_job = workflow.split("  publish:", 1)[0]
        self.assertIn("docker buildx build", build_job)
        self.assertIn("--output=type=cacheonly", build_job)
        self.assertNotIn("--push", build_job)

    def test_superseded_pull_request_builds_are_cancelled(self):
        workflow = (ROOT / ".github/workflows/publish-images.yml").read_text()
        build_job, publish_job = workflow.split("  publish:", 1)

        self.assertRegex(
            build_job,
            r"(?m)^    concurrency:\n"
            r"      group: publish-images-build-\$\{\{ github\.event\.pull_request\.number \}\}\n"
            r"      cancel-in-progress: true$",
        )
        self.assertIn("cancel-in-progress: false", publish_job)
        self.assertNotIn("cancel-in-progress: true", publish_job)

    def test_ci_runs_image_configuration_tests(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()

        self.assertIn("python3 -m unittest deploy.test_images", workflow)

    def test_deploy_configs_use_digest_pinned_runner_image(self):
        for name in ("hive.toml.school", "hive.toml.reef"):
            with self.subTest(config=name):
                config = tomllib.loads((ROOT / "deploy" / name).read_text())
                self.assertRegex(
                    config["sandbox"]["image"],
                    r"^ghcr\.io/tuna-os/hive-lite-runner@sha256:[0-9a-f]{64}$",
                )

    def test_daemon_data_directory_is_writable_by_runtime_user(self):
        containerfile = (ROOT / "deploy/Containerfile.daemon").read_text()

        self.assertRegex(containerfile, r"(?m)^RUN .*chown .* /data")
        self.assertRegex(containerfile, r"(?m)^USER 10001:10001")



if __name__ == "__main__":
    unittest.main()
