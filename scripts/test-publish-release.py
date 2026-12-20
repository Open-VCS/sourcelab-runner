"""Exercise the actual publisher/manifest with local bundles and a fake release store."""
import contextlib
import hashlib
import importlib.util
import io
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("publisher", Path(__file__).with_name("publish-release.py"))
publisher = importlib.util.module_from_spec(spec)
spec.loader.exec_module(publisher)
TAG, SHA = "v0.1.0", "a" * 40


class Store:
    def __init__(self):
        self.target, self.data, self.writes = None, None, []
        self.interrupt = False
        self.previous_latest, self.made_latest = None, None

    def latest(self):
        return self.previous_latest

    def tag_commit(self):
        return self.target

    def create_tag(self, commit):
        assert self.target is None
        self.target = commit
        self.writes.append("tag")

    def release(self):
        return self.data

    def create_draft(self, commit):
        assert self.data is None
        self.writes.append("draft")
        self.data = {"tag_name": TAG, "target_commitish": commit, "draft": True, "id": 1,
                     "prerelease": False, "assets": [], "html_url": "fixture"}

    def upload(self, paths):
        assert self.data["draft"]
        self.writes.append("upload")
        for path in paths:
            assert path.name not in {a["name"] for a in self.data["assets"]}
            self.data["assets"].append({"name": path.name, "state": "uploaded",
                                        "digest": "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest()})
            if self.interrupt:
                self.interrupt = False
                raise OSError("connection lost during upload")

    def publish(self, release_id, latest):
        self.made_latest = latest
        assert self.data["id"] == release_id
        assert self.data["draft"] and len(self.data["assets"]) == 14
        self.writes.append("publish")
        self.data["draft"] = False


class Publication(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.dir, self.store = Path(temp.name), Store()
        for arch, rpm in [("amd64", "x86_64"), ("arm64", "aarch64")]:
            for name in [f"sourcelab-runner-linux-{arch}.tar.gz", f"sourcelab-runner_0.1.0_{arch}.deb",
                         f"sourcelab-runner-0.1.0-1.{rpm}.rpm"]:
                self.asset(name)
        self.asset("sourcelab-runner-windows-amd64.zip")

    def asset(self, name, data=b"qualified fixture"):
        (self.dir / name).write_bytes(data)
        (self.dir / (name + ".sha256")).write_text(f"{hashlib.sha256(data).hexdigest()}  {name}\n")

    def run_publish(self):
        with contextlib.redirect_stdout(io.StringIO()):
            publisher.publish(self.store, TAG, SHA, self.dir)

    def test_new_and_rerun(self):
        self.run_publish()
        self.assertEqual(self.store.writes, ["tag", "draft", "upload", "publish"])
        self.assertTrue(self.store.made_latest)
        self.store.writes.clear()
        self.asset("sourcelab-runner-linux-amd64.tar.gz", b"rebuilt with fresh timestamp")
        self.run_publish()
        self.assertFalse(self.store.writes)

    def test_draft_with_default_target_and_exact_tag(self):
        self.store.target = SHA
        self.store.create_draft("main")  # target_commitish is advisory on an existing tag
        self.run_publish()
        self.assertEqual(self.store.writes, ["draft", "upload", "publish"])

    def test_replaced_draft_is_not_published(self):
        upload = self.store.upload
        def replace_during_upload(paths):
            upload(paths)
            self.store.data = dict(self.store.data, id=99)
        self.store.upload = replace_during_upload
        with self.assertRaisesRegex(ValueError, "changed while staging"):
            self.run_publish()
        self.assertNotIn("publish", self.store.writes)

    def test_out_of_order_release_does_not_rewind_latest(self):
        self.store.previous_latest = "v0.2.0"
        self.run_publish()
        self.assertFalse(self.store.made_latest)
        self.assertFalse(self.store.release()["draft"])

    def test_numeric_latest_and_prerelease_policy(self):
        self.assertTrue(publisher.is_new_latest("v1.10.0", "v1.9.99"))
        self.assertFalse(publisher.is_new_latest("v1.10.0", "v2.0.0"))
        self.assertFalse(publisher.is_new_latest("v2.1.0-rc.1", None))

    def test_existing_tag(self):
        self.store.target = SHA
        self.run_publish()
        self.assertEqual(self.store.writes, ["draft", "upload", "publish"])

    def test_tag_collision(self):
        self.store.target = "b" * 40
        with self.assertRaisesRegex(ValueError, "different commit"):
            self.run_publish()
        self.assertFalse(self.store.writes)

    def test_failed_upload_resumes_same_draft(self):
        self.store.interrupt = True
        with self.assertRaises(OSError):
            self.run_publish()
        self.assertTrue(self.store.release()["draft"])
        self.run_publish()
        self.assertEqual(self.store.writes, ["tag", "draft", "upload", "upload", "publish"])

    def test_failed_starter_never_deleted(self):
        self.store.target = SHA
        self.store.create_draft("main")
        self.store.release()["assets"].append({"name": "sourcelab-runner-windows-amd64.zip",
            "state": "starter", "size": 0, "digest": None})
        self.store.writes.clear()
        with self.assertRaisesRegex(ValueError, "incomplete draft upload"):
            self.run_publish()
        self.assertFalse(self.store.writes)

    def test_conflicting_unpublished_bytes_not_overwritten(self):
        self.store.interrupt = True
        with self.assertRaises(OSError):
            self.run_publish()
        self.store.release()["assets"][0]["digest"] = "sha256:" + "e" * 64
        self.store.writes.clear()
        with self.assertRaisesRegex(ValueError, "draft assets differ"):
            self.run_publish()
        self.assertFalse(self.store.writes)

    def test_public_incomplete_release_never_extended(self):
        self.run_publish()
        self.store.release()["assets"].pop()
        self.store.writes.clear()
        with self.assertRaisesRegex(ValueError, "incomplete"):
            self.run_publish()
        self.assertFalse(self.store.writes)

    def test_bad_public_sidecar_never_replaced(self):
        self.run_publish()
        self.store.release()["assets"][0]["digest"] = "sha256:" + "e" * 64
        self.store.writes.clear()
        with self.assertRaisesRegex(ValueError, "sidecar"):
            self.run_publish()
        self.assertFalse(self.store.writes)

    def test_missing_verified_windows_bundle_prevents_tag(self):
        (self.dir / "sourcelab-runner-windows-amd64.zip").unlink()
        with self.assertRaises(publisher.subprocess.CalledProcessError):
            self.run_publish()
        self.assertFalse(self.store.writes)


if __name__ == "__main__":
    unittest.main()
