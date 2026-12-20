"""Publish already-qualified Runner artifacts. No tag move or public asset overwrite."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def gh(*args):
    return subprocess.check_output(["gh", *args], text=True).strip()


class GitHub:
    def __init__(self, repo, tag):
        self.repo, self.tag = repo, tag

    def api(self, route, *args):
        return json.loads(gh("api", f"repos/{self.repo}/{route}", *args))

    def tag_commit(self):
        ref = f"refs/tags/{self.tag}"
        refs = self.api(f"git/matching-refs/tags/{self.tag}")
        obj = next((r["object"] for r in refs if r["ref"] == ref), None)
        while obj is not None and obj["type"] == "tag":  # existing annotated tags
            obj = self.api(f"git/tags/{obj['sha']}")["object"]
        if obj is not None and obj["type"] != "commit":
            raise ValueError(f"{ref} does not point to a commit")
        return obj["sha"] if obj else None

    def create_tag(self, commit):
        # The create-only endpoint rejects races. Never PATCH an existing ref.
        self.api("git/refs", "--method", "POST", "-f", f"ref=refs/tags/{self.tag}",
                 "-f", f"sha={commit}")

    def view(self, field, *tags):
        result = subprocess.run(
            ["gh", "release", "view", *tags, "--repo", self.repo, "--json", field],
            capture_output=True, text=True)
        if result.returncode:
            if result.stderr.strip() == "release not found":
                return None
            raise RuntimeError(result.stderr.strip() or "could not look up release")
        return json.loads(result.stdout)[field]

    def release(self):
        release_id = self.view("databaseId", self.tag)
        return self.api(f"releases/{int(release_id)}") if release_id else None

    def latest(self):
        return self.view("tagName")

    def create_draft(self, commit):
        args = ["--prerelease"] if "-" in self.tag else []
        gh("release", "create", self.tag, "--repo", self.repo, "--draft",
           "--target", commit, "--verify-tag", "--generate-notes", *args)

    def upload(self, paths):
        gh("release", "upload", self.tag, "--repo", self.repo, "--", *map(str, paths))

    def publish(self, release_id, latest):
        # Address the draft we verified, not another lookup by tag name.
        self.api(f"releases/{release_id}", "--method", "PATCH", "-F", "draft=false",
                 "-f", f"make_latest={str(latest).lower()}")


def remote_inventory(release, expected, tag):
    if not release or release["tag_name"] != tag or release["prerelease"] != ("-" in tag):
        raise ValueError("unexpected release or prerelease state")
    result = {}
    for asset in release["assets"]:
        name = asset["name"]
        digest = asset.get("digest") or ""
        if (release["draft"] and name in expected and asset["state"] == "starter"
                and asset.get("size") == 0 and not digest):
            raise ValueError(f"GitHub left an empty upload for {name}. See README: incomplete draft upload")
        if (name not in expected or name in result or asset["state"] != "uploaded"
                or not re.fullmatch(r"sha256:[0-9a-f]{64}", digest)):
            raise ValueError(f"unexpected, incomplete or unverifiable remote asset: {name}")
        result[name] = digest.removeprefix("sha256:")
    return result


def complete(remote, expected):
    if set(remote) != set(expected):
        raise ValueError("incomplete public release inventory")
    for name, digest in remote.items():
        if not name.endswith(".sha256"):
            sidecar = f"{digest}  {name}\n".encode()
            if remote[name + ".sha256"] != hashlib.sha256(sidecar).hexdigest():
                raise ValueError(f"remote SHA256 sidecar does not match {name}")


def is_new_latest(tag, current):
    # Called inside the publication job's repository-wide concurrency group.
    # Numeric ordering matters: 1.10.0 is newer than 1.9.99.
    if "-" in tag:
        return False
    if current is None:
        return True
    match = r"v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)"
    candidate, previous = re.fullmatch(match, tag), re.fullmatch(match, current)
    if not candidate or not previous:
        raise ValueError("cannot compare Runner's stable version with current Latest")
    return tuple(map(int, candidate.groups())) > tuple(map(int, previous.groups()))


def publish(store, tag, commit, directory):
    verify = Path(__file__).with_name("verify-release-bundles.sh")
    subprocess.run(["bash", verify, tag, directory], check=True)
    expected = {}
    for path in directory.iterdir():
        with path.open("rb") as f:
            expected[path.name] = hashlib.file_digest(f, "sha256").hexdigest()
    target = store.tag_commit()
    if target is None:
        store.create_tag(commit)
    if store.tag_commit() != commit:
        raise ValueError(f"{tag} belongs to a different commit; choose a new version")
    release = store.release()
    if release is None:
        store.create_draft(commit)
        release = store.release()
    remote = remote_inventory(release, expected, tag)
    if not release["draft"]:
        # A rebuild of the same commit can legitimately change package timestamps.
        # Check the original release's digest/sidecar pairs, never replace them.
        complete(remote, expected)
        print(f"{tag} is already published and complete: {release['html_url']}")
        return
    # GitHub ignores target_commitish when a tag already exists; it can report
    # the default branch even for a draft whose verified tag has this exact SHA.
    # Pin the immutable tag commit and the numeric draft ID, not that field.
    if any(expected[name] != digest for name, digest in remote.items()):
        raise ValueError("draft assets differ; re-run the failed job using its original artifacts")
    missing = sorted(set(expected) - set(remote))
    if missing:
        store.upload([directory / name for name in missing])
    staged_release = store.release()
    if (not staged_release or not staged_release["draft"]
            or staged_release["id"] != release["id"] or store.tag_commit() != commit):
        raise ValueError("draft or tag changed while staging")
    staged = remote_inventory(staged_release, expected, tag)
    if staged != expected:
        raise ValueError("draft assets do not match the qualified artifacts")
    complete(staged, expected)
    latest = False if release["prerelease"] else is_new_latest(tag, store.latest())
    store.publish(release["id"], latest)
    result = store.release()
    if not result or result["draft"] or result["id"] != release["id"]:
        raise ValueError("release was not published")
    if remote_inventory(result, expected, tag) != expected or store.tag_commit() != commit:
        raise ValueError("published assets or tag differ from the verified release")
    print(f"Published {tag}: {result['html_url']}")


if __name__ == "__main__":
    tag, commit, directory = sys.argv[1:]
    if not re.fullmatch(r"[a-f0-9]{40}", commit):
        sys.exit("expected an exact commit SHA")
    publish(GitHub(os.environ["GITHUB_REPOSITORY"], tag), tag, commit, Path(directory))
