import json
import os
import unittest
from unittest.mock import patch

import check_v0480 as recovery


class RecoveryTest(unittest.TestCase):
    def setUp(self):
        self.tag = {
            "ref": "refs/tags/v0.48.0",
            "object": {"type": "commit", "sha": recovery.COMMIT},
        }
        self.assets = [
            dict(name=name, id=asset_id, digest=digest, state="uploaded", size=1)
            for name, (asset_id, digest) in recovery.ORIGINAL.items()
        ]
        self.release = dict(
            id=488371571, tag_name="v0.48.0", draft=True, immutable=False,
            prerelease=False, assets=self.assets,
        )
        self.enterContext(patch.object(recovery, "api", self.read))
        self.enterContext(patch.dict(os.environ, SHA256="a" * 64))

    def read(self, path, *args):
        if path == "git/ref/tags/v0.48.0":
            return json.dumps(self.tag)
        if path == "releases/488371571":
            return json.dumps(self.release)
        if path.startswith("releases/assets/"):
            return b"bad download"
        self.fail(path)

    def test_original_draft_only(self):
        recovery.check("preflight")
        for change in [
            dict(draft=False), dict(immutable=True), dict(prerelease=True),
            dict(id=1), dict(tag_name="other"),
        ]:
            with self.subTest(change=change), patch.dict(self.release, change):
                self.assertRaises(SystemExit, recovery.check, "preflight")
        self.tag["object"]["sha"] = "0" * 40
        self.assertRaises(SystemExit, recovery.check, "preflight")

    def test_preserve_original_assets(self):
        for change in [
            dict(state="starter"), dict(id=1), dict(size=0), dict(digest="changed")
        ]:
            with self.subTest(change=change), patch.dict(self.assets[0], change):
                self.assertRaises(SystemExit, recovery.check, "resume")
        self.assets.append(self.assets[0])
        self.assertRaises(SystemExit, recovery.check, "resume")

    def test_resume_only_with_same_signed_installer(self):
        self.assertNotIn(recovery.MSI, recovery.inventory("resume"))
        self.assertRaises(SystemExit, recovery.check, "complete")
        installer = dict(
            name=recovery.MSI, id=7, state="uploaded", size=1, digest="sha256:" + "a" * 64
        )
        self.assets.append(installer)
        self.assertRaises(SystemExit, recovery.check, "preflight")
        self.assertIn(recovery.MSI, recovery.inventory("resume"))
        with self.assertRaisesRegex(SystemExit, "Checksum mismatch"):
            recovery.check("complete")
        self.release.update(draft=False, immutable=True)
        recovery.check("published")
        self.release.update(draft=True, immutable=False)
        installer["digest"] = "sha256:" + "b" * 64
        self.assertRaises(SystemExit, recovery.check, "resume")
