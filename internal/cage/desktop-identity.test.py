import hashlib
import io
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from uuid import UUID

SOURCE = Path(__file__).resolve().parent / "desktop-identity.py"
spec = importlib.util.spec_from_file_location("desktop_identity", SOURCE)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)

ACCOUNT = str(UUID(int=1))
ORG = str(UUID(int=2))
EMAIL = "alice@example.com"


class DesktopIdentityTests(unittest.TestCase):
    def parse(self, text):
        events = []
        module.collect(io.BytesIO(text.encode("utf-8")), events.append)
        return events

    def test_subscription_account_omits_auth_method_and_keeps_legacy_shape(self):
        events = self.parse(
            '[MAIN_LOG] 2026-01-01 00:00:00 [debug] [DATAPROVIDER] Setting "current-account" to: {\n'
            f"  isLoggedOut: false,\n  accountUuid: '{ACCOUNT}',\n"
            f"  organizationUuid: '{ORG}',\n  emailAddress: '{EMAIL}',\n"
            "  billingType: 'stripe_subscription',\n}\n"
        )
        self.assertEqual(
            events,
            [{"logged_in": True, "email": EMAIL, "organization": ORG, "account_uuid": ACCOUNT}],
        )

    def test_console_api_login_variants_emit_console_auth_method(self):
        variants = [
            "  authMethod: 'console',\n",
            "  billingType: 'api',\n",
            "  loginMethod: 'claude_console',\n",
            "  organizationType: 'api',\n",
            "  isConsoleAccount: true,\n",
            "  isApiAccount: true,\n",
        ]
        for extra in variants:
            with self.subTest(extra=extra.strip()):
                events = self.parse(
                    '[MAIN_LOG] 2026-01-01 00:00:00 [debug] [DATAPROVIDER] Setting "current-account" to: {\n'
                    f"  isLoggedOut: false,\n  accountUuid: '{ACCOUNT}',\n"
                    f"  organizationUuid: '{ORG}',\n  emailAddress: '{EMAIL}',\n"
                    f"{extra}}}\n"
                )
                self.assertEqual(
                    events,
                    [{
                        "logged_in": True,
                        "email": EMAIL,
                        "organization": ORG,
                        "account_uuid": ACCOUNT,
                        "auth_method": "console",
                    }],
                )

    def test_console_3p_synthetic_desktop_payload_emits_console_auth_method(self):
        events = self.parse(
            '[MAIN_LOG] 2026-12-16 19:02:19 [debug] [DATAPROVIDER] Setting "current-account" to: {\n'
            "  isLoggedOut: false,\n"
            f"  organizationUuid: '{ORG}',\n"
            "  organizationIsProOrMax: true,\n"
            "  paidAccountTier: 'claude_pro',\n"
            f"  accountUuid: '{ACCOUNT}',\n"
            "  displayName: '',\n"
            "  fullName: '',\n"
            f"  accountTaggedId: 'cowork_3p_{ACCOUNT}',\n"
            "  emailAddress: 'cowork-3p@localhost'\n"
            "}\n"
        )
        self.assertEqual(
            events,
            [{
                "logged_in": True,
                "email": "cowork-3p@localhost",
                "organization": ORG,
                "account_uuid": ACCOUNT,
                "auth_method": "console",
            }],
        )

    def test_console_login_without_account_uuid_still_publishes_console_identity(self):
        with tempfile.TemporaryDirectory() as tmp:
            account_json = Path(tmp) / "account.json"
            subprocess.run(
                [sys.executable, "-I", str(SOURCE), str(account_json)],
                input=(
                    '[MAIN_LOG] 2026-01-01 00:00:00 [debug] [DATAPROVIDER] Setting "current-account" to: {\n'
                    f"  isLoggedOut: false,\n  organizationUuid: 'org_console_123',\n"
                    f"  emailAddress: '{EMAIL}',\n  authMethod: 'console',\n}}\n"
                ),
                text=True,
                capture_output=True,
                check=True,
            )
            self.assertEqual(
                json.loads(account_json.read_text(encoding="utf-8")),
                {
                    "logged_in": True,
                    "email": EMAIL,
                    "organization": "org_console_123",
                    "auth_method": "console",
                },
            )

    def test_console_and_subscription_subjects_are_distinct(self):
        sub_claude = hashlib.sha256(f"{EMAIL}\n{ORG}".encode()).hexdigest()
        sub_console = hashlib.sha256(f"{EMAIL}\n{ORG}\nconsole".encode()).hexdigest()
        self.assertNotEqual(sub_claude, sub_console)

    def test_identity_log_records_diagnostic_fields_without_leaking_pii(self):
        with tempfile.TemporaryDirectory() as tmp:
            account_json = Path(tmp) / "account.json"
            proc = subprocess.run(
                [sys.executable, "-I", str(SOURCE), str(account_json)],
                input=(
                    '[MAIN_LOG] 2026-01-01 00:00:00 [debug] [DATAPROVIDER] Setting "current-account" to: {\n'
                    f"  isLoggedOut: false,\n  accountUuid: '{ACCOUNT}',\n"
                    f"  organizationUuid: '{ORG}',\n  emailAddress: '{EMAIL}',\n"
                    "  authMethod: 'console',\n  customDesktopField: 'opaque',\n}\n"
                ),
                text=True,
                capture_output=True,
                check=True,
            )
            # Without CAGE_DESKTOP_IDENTITY_LOG=1 stderr stays quiet for legacy callers.
            self.assertEqual(proc.stderr, "")
            log_text = (Path(tmp) / "identity.log").read_text(encoding="utf-8")
            self.assertIn("login_mode=console", log_text)
            self.assertIn("raw_authMethod=console", log_text)
            self.assertIn("extra_keys=customDesktopField", log_text)
            self.assertNotIn(EMAIL, log_text)
            self.assertNotIn(ACCOUNT, log_text)
            self.assertNotIn(ORG, log_text)

            # With CAGE_DESKTOP_IDENTITY_LOG=1 diagnostics also go to stderr for systemd journal.
            proc_stderr = subprocess.run(
                [sys.executable, "-I", str(SOURCE), str(account_json)],
                env={**os.environ, "CAGE_DESKTOP_IDENTITY_LOG": "1"},
                input=(
                    '[MAIN_LOG] 2026-01-01 00:00:00 [debug] [DATAPROVIDER] Setting "current-account" to: {\n'
                    f"  isLoggedOut: false,\n  accountUuid: '{ACCOUNT}',\n"
                    f"  organizationUuid: '{ORG}',\n  emailAddress: '{EMAIL}',\n"
                    "  billingType: 'api',\n}\n"
                ),
                text=True,
                capture_output=True,
                check=True,
            )
            self.assertIn("[desktop-identity]", proc_stderr.stderr)
            self.assertIn("login_mode=console", proc_stderr.stderr)
            self.assertIn("raw_billingType=api", proc_stderr.stderr)
            self.assertNotIn(EMAIL, proc_stderr.stderr)


if __name__ == "__main__":
    unittest.main()
