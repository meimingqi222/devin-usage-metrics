"""Tests for the privacy gate (scripts/privacy_scan.py)."""

import importlib.util
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SPEC = importlib.util.spec_from_file_location("privacy_scan", ROOT / "scripts" / "privacy_scan.py")
privacy = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(privacy)

ALLOW = privacy.Allowlist((ROOT / "scripts" / "privacy_allowlist.txt").read_text(encoding="utf-8"))

# Fixtures are assembled so this file never holds a token-shaped literal.
SESSION_TOKEN = "devin-session" + "-token$" + "abcdefghijklmnopqrstuvwxyz0123456789"
GITHUB_TOKEN = "gh" + "p_" + "abcdefghijklmnopqrstuvwx"
AUTH1_TOKEN = "auth" + "1_" + "abcdefghijklmnopqrstuvwx"


def patterns(text):
    return [name for _, name, _ in privacy.scan_text("fixture.go", text, ALLOW)]


class FlagsPersonalData(unittest.TestCase):
    def test_private_address(self):
        self.assertIn("email", patterns("owner: someone@corp-mail.example"))

    def test_session_token(self):
        self.assertIn("session-token", patterns(f'windsurf_api_key = "{SESSION_TOKEN}"'))

    def test_auth1_token(self):
        self.assertIn("auth1-token", patterns(f"auth1_token = {AUTH1_TOKEN}"))

    def test_github_token(self):
        self.assertIn("github-token", patterns(f"token: {GITHUB_TOKEN}"))

    def test_windows_home(self):
        self.assertIn("home-dir", patterns(r"path: C:\Users\someone\AppData\Local"))

    def test_unix_home(self):
        self.assertIn("home-dir", patterns("/home/someone/.config"))

    def test_private_key_block(self):
        self.assertIn("private-key", patterns("-----BEGIN " + "OPENSSH " + "PRIVATE KEY-----"))
        self.assertIn("private-key", patterns("-----BEGIN RSA PRIVATE KEY-----"))

    def test_provider_api_keys(self):
        # Fixtures are assembled so this file never holds a key-shaped literal.
        self.assertIn("openai-key", patterns('k = "sk-' + "proj-" + "AbCdEfGhIjKlMnOpQrStUv" + '"'))
        self.assertIn("google-key", patterns('k = "AIza' + "SyD4iE2xVbNmLpQrStUvWxYz0123456789ab" + '"'))
        self.assertIn("slack-token", patterns('k = "xox' + "b-" + "123456789012-abcdefghijkl" + '"'))
        self.assertIn("stripe-key", patterns('k = "sk_' + "live_" + "4eC39HqLyjWDarjtT1zdp7dc" + '"'))

    def test_jwt(self):
        segment = "eyJ" + "hbGciOiJIUzI1NiJ9"
        jwt = segment + "." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0" + "." + "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJVadQssw5c"
        self.assertIn("jwt", patterns(f"token: {jwt}"))

    def test_provider_identity(self):
        self.assertIn("devin-identity", patterns("org_id: org-3f06a7bde6664a5a86ddfe90820123d6"))

    def test_findings_are_masked(self):
        found = privacy.scan_text("fixture.go", f'k = "{SESSION_TOKEN}"', ALLOW)
        self.assertTrue(found)
        for _, _, masked in found:
            self.assertNotIn(SESSION_TOKEN, masked)


class AcceptsDocumentedValues(unittest.TestCase):
    def test_documentation_address(self):
        self.assertEqual(patterns("contact: support@example.com"), [])

    def test_placeholder_home(self):
        self.assertEqual(patterns(r"path: C:\Users\user\AppData\Local"), [])
        self.assertEqual(patterns("/Users/user/Library"), [])

    def test_short_fixture_tokens(self):
        self.assertEqual(patterns('k = "devin-session' + '-token$ide"'), [])
        self.assertEqual(patterns('k = "devin-session' + '-token$rejected"'), [])

    def test_url(self):
        self.assertEqual(patterns("see https://github.com/meimingqi222/devin-usage-metrics"), [])

    def test_noreply_identity(self):
        self.assertEqual(patterns("author: 31771274+meimingqi222@users.noreply.github.com"), [])


class MaskKeepsValuesUnreadable(unittest.TestCase):
    def test_mask(self):
        self.assertEqual(privacy.mask("someone@corp-mail.example"), "som***")

    def test_short_mask(self):
        self.assertEqual(privacy.mask("ab"), "**")


class RepositoryIsClean(unittest.TestCase):
    def test_working_tree(self):
        findings = privacy.scan_tracked(ALLOW)
        self.assertEqual(
            findings,
            [],
            "\n".join(f"{where}: {name}: {masked!r}" for where, name, masked in findings),
        )


if __name__ == "__main__":
    unittest.main()
