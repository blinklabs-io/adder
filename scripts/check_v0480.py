"""Fail closed if the original v0.48.0 tag or release inventory changes."""

import hashlib
import json
import os
import re
import subprocess
import sys

COMMIT = "0aea5322e6778445381677745c6dc50d1bf2c51c"
MSI = "adder-v0.48.0-windows-arm64.msi"
NOTES_SHA256 = "a2506562e6cd19db28c923618cfbf0c6261c792a089bd35ca0d01f5e56314316"
RELEASE = 488371571
TAG = "v0.48.0"
ORIGINAL = {
    "adder-0.48.0-darwin-arm64.pkg": (
        902654370,
        "sha256:18fd4acf854841a20824da08d4212a44dff5549f27947de0537be98914a8ac3f",
    ),
    "adder-v0.48.0-freebsd-amd64.tar.gz": (
        902651220,
        "sha256:6d915d652e9d47ec55479a9a043762b81d3f2fe565c689caa68c561f80d45ffc",
    ),
    "adder-v0.48.0-freebsd-arm64.tar.gz": (
        902658727,
        "sha256:8d109cfb747edda6e200b524423955afff7daa78cdc99a01de8e6ca271f15205",
    ),
    "adder-v0.48.0-linux-amd64.tar.gz": (
        902668231,
        "sha256:f5e0321e4ec3408041776f79df4cb50886f844fe7f87db33dbb905b9fecd67c4",
    ),
    "adder-v0.48.0-linux-arm64.tar.gz": (
        902662731,
        "sha256:24b114602d5f7b6542dfc46c3ce2c63e4f450dcaa191b58c4eb84f76ea0172ec",
    ),
    "adder-v0.48.0-windows-amd64.msi": (
        902675258,
        "sha256:71d47e32352fe03785398e5ac5a3dbdccddfd7cddfa92e458b0670fcf4c6c088",
    ),
}


def api(path, *args):
    return subprocess.check_output(
        ["gh", "api", f"repos/blinklabs-io/adder/{path}", *args]
    )


def inventory(stage):
    release = json.loads(api(f"releases/{RELEASE}"))
    tag = json.loads(api(f"git/ref/tags/{TAG}"))
    if (
        tag["ref"] != f"refs/tags/{TAG}"
        or tag["object"]["type"] != "commit"
        or tag["object"]["sha"] != COMMIT
    ):
        raise SystemExit("Unexpected release tag")
    draft = release["draft"]
    if (
        release["id"] != RELEASE
        or release["tag_name"] != TAG
        or release["name"] != TAG
        or release["target_commitish"] != "main"
        or hashlib.sha256(release["body"].encode()).hexdigest() != NOTES_SHA256
        or release["prerelease"] is not False
        or not isinstance(draft, bool)
        or (stage in ("preflight", "complete") and not draft)
        or (stage == "published" and draft)
        or (draft and release["immutable"] is not False)
    ):
        raise SystemExit("Unexpected release state")

    assets = {a["name"]: a for a in release["assets"]}
    if len(assets) != len(release["assets"]) or assets.keys() - {MSI} != ORIGINAL.keys():
        raise SystemExit("Unexpected asset list")
    for name, (asset_id, digest) in ORIGINAL.items():
        verify_asset(assets[name], digest, asset_id)

    installer = assets.get(MSI)
    if (
        installer and draft and installer["state"] == "starter"
        and installer["size"] == 0 and not installer.get("digest")
    ):
        raise SystemExit(
            f"Interrupted upload of {MSI}. Once uploads stop, have a maintainer "
            f"confirm asset {installer['id']} is still an empty starter on draft "
            f"{RELEASE}, remove only that placeholder, then retry the failed job."
        )
    if stage == "preflight":
        if installer:
            raise SystemExit("Installer already exists. Retry the failed publish job.")
    else:
        digest = os.environ["SHA256"]
        if not re.fullmatch("[0-9a-f]{64}", digest):
            raise SystemExit("Invalid installer digest")
        if installer:
            verify_asset(installer, "sha256:" + digest)
        elif stage != "resume" or not draft:
            raise SystemExit("Missing Windows ARM64 installer")
    # Download counters can change between reads.
    return draft, {name: (a["id"], a["digest"], a["size"]) for name, a in assets.items()}


def verify_asset(asset, digest, original_id=None):
    if (
        asset["state"] != "uploaded"
        or asset["size"] <= 0
        or (original_id is not None and asset["id"] != original_id)
        or asset["digest"] != digest
    ):
        raise SystemExit(f"Unexpected asset: {asset['name']}")


def check(stage):
    draft, assets = inventory(stage)
    if stage == "preflight":
        return
    if stage == "resume" and draft:
        return "present" if MSI in assets else "missing"
    for name, (asset_id, digest, size) in assets.items():
        data = api(f"releases/assets/{asset_id}", "-H", "Accept: application/octet-stream")
        if len(data) != size or "sha256:" + hashlib.sha256(data).hexdigest() != digest:
            raise SystemExit(f"Checksum mismatch: {name}")
    # Re-read the tag and inventory after the slow downloads, including on retries.
    if inventory(stage) != (draft, assets):
        raise SystemExit("Release assets changed during verification")
    if stage == "resume":
        return "published"


if __name__ == "__main__":
    stage = sys.argv[1] if len(sys.argv) == 2 else "preflight"
    if len(sys.argv) > 2 or stage not in {"preflight", "resume", "complete", "published"}:
        raise SystemExit("Unknown recovery stage")
    result = check(stage)
    if stage == "resume":
        print(result)
