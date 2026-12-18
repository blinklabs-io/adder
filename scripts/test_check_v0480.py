import hashlib
import json
import os
import unittest
from unittest.mock import patch

import check_v0480 as recovery


def digest(data):
    return hashlib.sha256(data).hexdigest()


class RecoveryTest(unittest.TestCase):
    def setUp(self):
        self.tag = {
            "ref": "refs/tags/v0.48.0",
            "object": {"type": "commit", "sha": recovery.COMMIT},
        }
        self.downloads = {}
        self.assets = []
        originals = {}
        for name, (asset_id, _) in recovery.ORIGINAL.items():
            data = name.encode()
            self.downloads[asset_id] = data
            checksum = "sha256:" + digest(data)
            originals[name] = (asset_id, checksum)
            self.assets.append(dict(
                name=name, id=asset_id, digest=checksum, state="uploaded", size=len(data)
            ))
        self.downloads[7] = b"installer"
        self.installer = dict(
            name=recovery.MSI, id=7, state="uploaded", size=len(self.downloads[7]),
            digest="sha256:" + digest(self.downloads[7]),
        )
        self.release = dict(
            id=488371571, tag_name="v0.48.0", draft=True, immutable=False,
            prerelease=False, assets=self.assets, name="v0.48.0", body="notes",
            target_commitish="main",
        )
        self.enterContext(patch.object(recovery, "api", self.read))
        self.enterContext(patch.object(recovery, "ORIGINAL", originals))
        self.enterContext(patch.object(recovery, "NOTES_SHA256", digest(b"notes")))
        self.enterContext(patch.dict(os.environ, SHA256=digest(self.downloads[7])))

    def read(self, path, *args):
        if path == "git/ref/tags/v0.48.0":
            return json.dumps(self.tag)
        if path == "releases/488371571":
            return json.dumps(self.release)
        if path.startswith("releases/assets/"):
            return self.downloads[int(path.split("/")[-1])]
        self.fail(path)

    def test_original_draft_only(self):
        recovery.check("preflight")
        for change in [
            dict(draft=False), dict(immutable=True), dict(prerelease=True),
            dict(id=1), dict(tag_name="other"), dict(body="edited"), dict(name="other"),
            dict(target_commitish="other"),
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
        self.assertEqual(recovery.check("resume"), "missing")
        self.assertRaises(SystemExit, recovery.check, "complete")
        self.assets.append(self.installer)
        self.assertRaises(SystemExit, recovery.check, "preflight")
        self.assertEqual(recovery.check("resume"), "present")
        recovery.check("complete")
        self.installer["digest"] = "sha256:" + "b" * 64
        self.assertRaises(SystemExit, recovery.check, "resume")

    def test_corrupt_installer_download(self):
        self.assets.append(self.installer)
        self.downloads[7] = b"corrupted"
        with self.assertRaises(SystemExit) as error:
            recovery.check("complete")
        self.assertEqual(str(error.exception), f"Checksum mismatch: {recovery.MSI}")

    def test_published_retry_verifies_all_downloads(self):
        self.release.update(draft=False, immutable=True)
        self.assertRaises(SystemExit, recovery.check, "resume")
        self.assets.append(self.installer)
        self.assertEqual(recovery.check("resume"), "published")
        recovery.check("published")
        self.assertRaises(SystemExit, recovery.check, "complete")
        for asset in self.assets:
            with self.subTest(name=asset["name"]), patch.dict(
                self.downloads, {asset["id"]: b"x" * asset["size"]}
            ):
                with self.assertRaises(SystemExit) as error:
                    recovery.check("resume")
                self.assertEqual(str(error.exception), f"Checksum mismatch: {asset['name']}")

    def test_empty_starter_requires_cleanup(self):
        self.assets.append(self.installer)
        self.installer.update(state="starter", size=0, digest=None)
        for stage in ["preflight", "resume"]:
            with self.assertRaisesRegex(SystemExit, "empty starter"):
                recovery.check(stage)
        self.installer.update(state="uploaded")
        with self.assertRaisesRegex(SystemExit, "Unexpected asset"):
            recovery.check("resume")

    def test_asset_replaced_during_download(self):
        self.assets.append(self.installer)

        def replace(path, *args):
            data = self.read(path, *args)
            if path == "releases/assets/7":
                self.installer.update(id=8)
            return data

        with patch.object(recovery, "api", replace):
            with self.assertRaisesRegex(SystemExit, "assets changed"):
                recovery.check("complete")
