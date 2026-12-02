import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

GUARD = Path(__file__).resolve().parents[2] / ".github/scripts/check_secrets.py"


class SecretGuardTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.repo = Path(directory.name)
        self.git("init", "--quiet")
        self.git("config", "user.name", "Integration Fixture")
        self.git("config", "user.email", "integration@example.invalid")
        self.git("config", "commit.gpgsign", "false")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, capture_output=True, check=True)

    def stage(self, name, content):
        path = self.repo / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        self.git("add", "--force", "--", name)

    def scan(self):
        return subprocess.run(
            [sys.executable, str(GUARD)],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_accepts_empty_template_and_public_ssh_key(self):
        self.stage("prod.env.example", "OPENAI_API_KEY=\n")
        self.stage("id_ed25519.pub", "public SSH key fixture\n")
        self.git("commit", "--quiet", "-m", "Safe fixtures")
        self.assertEqual(self.scan().returncode, 0)

    def test_rejects_forced_environment_path(self):
        self.stage("prod.env", "MODE=fixture\n")
        result = self.scan()
        self.assertEqual(result.returncode, 1)
        self.assertIn("environment or private-key path", result.stderr)
        self.assertNotIn("prod.env", result.stderr)

    def test_rejects_extensionless_secret_in_reserved_directory(self):
        self.stage("deploy/.secrets/database-password", "opaque fixture")
        result = self.scan()
        self.assertEqual(result.returncode, 1)
        self.assertIn("environment or private-key path", result.stderr)
        self.assertNotIn("database-password", result.stderr)

    def test_rejects_secret_in_template_removed_from_current_revision(self):
        fixture = "sk-" + "a" * 40
        self.stage(".env.example", f"OPENAI_API_KEY={fixture}\n")
        self.git("commit", "--quiet", "-m", "Add fixture")
        self.git("rm", "--quiet", ".env.example")
        self.git("commit", "--quiet", "-m", "Remove fixture")
        result = self.scan()
        self.assertEqual(result.returncode, 1)
        self.assertIn("OpenAI token candidate", result.stderr)
        self.assertNotIn(fixture, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
