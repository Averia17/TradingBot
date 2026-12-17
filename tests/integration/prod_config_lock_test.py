import contextlib
import hashlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
from deploy import prod_config_lock


class ProductionConfigLockTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.env = self.root / "prod config.env"
        self.env.write_bytes(b"TRADINGBOT_PROD_WALLET=approved-wallet\n")
        self.settings = self.root / "settings.json"
        self.settings.write_bytes(b'{"owner":"approved-wallet"}')
        self.archive = self.root / "archive"
        self.archive.mkdir()
        self.secret = self.root / "secret"
        self.secret.write_bytes(b"synthetic-private-value")
        self.release = self.root / "release.lock"
        self.model = {
            "services": {
                "jupiter-autotrade": {
                    "environment": {"TRADINGBOT_JUPITER_WALLET": "approved-wallet"},
                    "volumes": [
                        {"type": "bind", "source": str(self.settings), "target": "/settings"},
                        {"type": "bind", "source": str(self.archive), "target": "/archive", "read_only": True},
                    ],
                },
            },
            "secrets": {"wallet_api": {"file": str(self.secret)}},
        }
        render = patch.object(prod_config_lock, "render_compose", return_value=self.model)
        render.start()
        self.addCleanup(render.stop)
        self.endpoint_patch = patch.object(prod_config_lock, "docker_endpoint", return_value="unix:///fixture.sock")
        self.endpoint_patch.start()
        self.addCleanup(self.endpoint_patch.stop)

    def make_lock(self):
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            prod_config_lock.make_lock(self.env, self.release)
        digest = output.getvalue().strip()
        self.assertEqual(digest, hashlib.sha256(self.release.read_bytes()).hexdigest())
        self.assertEqual(set(json.loads(self.release.read_bytes())), {"schema_version", "inputs_sha256"})
        self.assertNotIn(self.secret.read_bytes(), self.release.read_bytes())
        self.assertNotIn(hashlib.sha256(self.secret.read_bytes()).hexdigest().encode(), self.release.read_bytes())
        return digest

    def test_exact_input_binding(self):
        digest = self.make_lock()
        prod_config_lock.verify_lock(self.env, self.release, digest)
        for path in (self.env, self.settings, self.secret):
            with self.subTest(path=path.name):
                original = path.read_bytes()
                path.write_bytes(original + b"\n")
                try:
                    with self.assertRaises(prod_config_lock.LockError):
                        prod_config_lock.verify_lock(self.env, self.release, digest)
                finally:
                    path.write_bytes(original)
        self.model["services"]["jupiter-autotrade"]["environment"]["TRADINGBOT_JUPITER_WALLET"] = "other"
        with self.assertRaises(prod_config_lock.LockError):
            prod_config_lock.verify_lock(self.env, self.release, digest)

    def test_paths_and_external_pin(self):
        digest = self.make_lock()
        different = self.root / "same bytes.secret"
        different.write_bytes(self.secret.read_bytes())
        self.model["secrets"]["wallet_api"]["file"] = str(different)
        with self.assertRaises(prod_config_lock.LockError):
            prod_config_lock.verify_lock(self.env, self.release, digest)
        self.release.write_bytes(self.release.read_bytes() + b"\n")
        with self.assertRaisesRegex(prod_config_lock.LockError, "approved SHA-256"):
            prod_config_lock.verify_lock(self.env, self.release, digest)

    def test_operations_overlay_must_match_approved_lock(self):
        overlay = self.root / "operations.yaml"
        overlay.write_text("services: {}\n", encoding="utf-8")
        with patch.object(prod_config_lock, "OPERATIONS_FILE", overlay):
            output = io.StringIO()
            with contextlib.redirect_stdout(output):
                prod_config_lock.make_lock(self.env, self.release, operations=True)
            digest = output.getvalue().strip()
            prod_config_lock.verify_lock(self.env, self.release, digest, operations=True)
            with self.assertRaises(prod_config_lock.LockError):
                prod_config_lock.verify_lock(self.env, self.release, digest)
            overlay.write_text("services: {}\n# changed\n", encoding="utf-8")
            with self.assertRaises(prod_config_lock.LockError):
                prod_config_lock.verify_lock(self.env, self.release, digest, operations=True)

    def test_mutable_archive_contents_are_excluded(self):
        digest = self.make_lock()
        (self.archive / "new market data").write_bytes(b"archive refreshed")
        prod_config_lock.verify_lock(self.env, self.release, digest)
        with self.assertRaises(prod_config_lock.LockError):
            prod_config_lock.make_lock(self.env, self.release)

    def test_jupiter_report_overlay_and_token_are_pinned(self):
        overlay = self.root / "jupiter-reports.yaml"
        overlay.write_text("services: {}\n", encoding="utf-8")
        credential = self.root / "report-token"
        credential.write_text("fixture-report-token", encoding="ascii")
        self.model["secrets"]["jupiter_research_report_token"] = {"file": str(credential)}
        with patch.object(prod_config_lock, "JUPITER_REPORTS_FILE", overlay):
            output = io.StringIO()
            with contextlib.redirect_stdout(output):
                prod_config_lock.make_lock(self.env, self.release, operations=True, jupiter_reports=True)
            digest = output.getvalue().strip()
            prod_config_lock.verify_lock(self.env, self.release, digest, operations=True, jupiter_reports=True)
            with self.assertRaises(prod_config_lock.LockError):
                prod_config_lock.verify_lock(self.env, self.release, digest, operations=True)
            credential.write_text("rotated-fixture-token", encoding="ascii")
            with self.assertRaises(prod_config_lock.LockError):
                prod_config_lock.verify_lock(self.env, self.release, digest, operations=True, jupiter_reports=True)

    def test_market_follow_up_overlay_must_match_approved_lock(self):
        overlay = self.root / "market-follow-up.yaml"
        overlay.write_text("services: {}\n", encoding="utf-8")
        with patch.object(prod_config_lock, "MARKET_FOLLOW_UP_FILE", overlay):
            output = io.StringIO()
            with contextlib.redirect_stdout(output):
                prod_config_lock.make_lock(self.env, self.release, market_follow_up=True)
            digest = output.getvalue().strip()
            prod_config_lock.verify_lock(self.env, self.release, digest, market_follow_up=True)
            with self.assertRaises(prod_config_lock.LockError):
                prod_config_lock.verify_lock(self.env, self.release, digest)
            overlay.write_text("services: {}\n# changed\n", encoding="utf-8")
            with self.assertRaises(prod_config_lock.LockError):
                prod_config_lock.verify_lock(self.env, self.release, digest, market_follow_up=True)

    def test_inherited_environment_is_scrubbed(self):
        with patch.dict(os.environ, {"TRADINGBOT_PROD_WALLET": "wrong", "compose_profiles": "live", "DOCKER_CONTEXT": "fixture"}):
            environment = prod_config_lock.compose_environment()
        self.assertNotIn("TRADINGBOT_PROD_WALLET", environment)
        self.assertNotIn("compose_profiles", environment)
        self.assertEqual(environment["COMPOSE_PROFILES"], "")
        self.assertEqual(environment["DOCKER_CONTEXT"], "fixture")

    def test_remote_endpoint_and_sensitive_docker_errors_are_rejected(self):
        self.endpoint_patch.stop()
        with self.assertRaisesRegex(prod_config_lock.LockError, "local Docker endpoint"):
            prod_config_lock.docker_endpoint({"DOCKER_HOST": "ssh://synthetic.example"})
        secret_diagnostic = b"synthetic-private-diagnostic"
        failure = subprocess.CalledProcessError(1, "docker", stderr=secret_diagnostic)
        with patch.object(prod_config_lock.subprocess, "run", side_effect=failure):
            with self.assertRaises(prod_config_lock.LockError) as error:
                prod_config_lock.capture_docker(["compose", "config"], {})
        self.assertNotIn(secret_diagnostic.decode(), str(error.exception))


if __name__ == "__main__":
    unittest.main()
