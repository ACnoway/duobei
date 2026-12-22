import unittest

from release_meta import metadata


class ReleaseTest(unittest.TestCase):
    def setUp(self):
        self.commit = "a" * 40
        self.env = {
            "GITHUB_SHA": self.commit,
            "GITHUB_REPOSITORY": "ACnoway/duobei",
            "GITHUB_REF": "refs/heads/master",
            "GITHUB_EVENT_NAME": "workflow_dispatch",
        }
        self.refs = {
            "HEAD^{commit}": self.commit,
            self.commit + "^{commit}": self.commit,
            "refs/tags/v0.4.0": "b" * 40,  # annotated tag
            "b" * 40 + "^{commit}": self.commit,
            "refs/tags/v0.4.0-rc.1": self.commit,  # lightweight tag
        }

    def run_meta(self, **inputs):
        return metadata({**self.env, **inputs}, self.refs.__getitem__)

    def test_manual_defaults_to_dry_run(self):
        result = self.run_meta()
        self.assertEqual(result["should_publish"], "false")
        self.assertEqual(result["version"], "0.0.0-dev.aaaaaaaaaaaa")
        self.assertNotIn(":latest", result["image_tags"])
        self.assertEqual(self.run_meta(INPUT_TAG="v0.4.0")["should_publish"], "false")
        self.assertEqual(self.run_meta(INPUT_PUBLISH="true")["should_publish"], "false")

    def test_version_and_aliases(self):
        result = self.run_meta(GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v0.4.0")
        self.assertEqual(result["should_publish"], "true")
        self.assertEqual(result["tag_object"], "b" * 40)
        self.assertEqual(result["version"], "0.4.0")
        self.assertIn("ghcr.io/acnoway/duobei:0.4.0", result["image_tags"].split(","))
        self.assertIn(":latest", result["image_tags"])
        self.assertEqual(result["agent_image"], "ghcr.io/acnoway/duobei-agent")
        self.assertEqual(result["agent_image_tags"], result["image_tags"].replace("duobei:", "duobei-agent:"))
        with self.assertRaises(ValueError):
            self.run_meta(GITHUB_EVENT_NAME="push", GITHUB_REF="refs/heads/master")
        pre = self.run_meta(GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v0.4.0-rc.1")
        self.assertEqual(pre["should_publish"], "true")
        self.assertEqual(pre["is_prerelease"], "true")
        self.assertEqual(len(pre["image_tags"].split(",")), 2)
        self.assertNotIn(":latest", pre["agent_image_tags"])
        self.assertIn("ghcr.io/acnoway/duobei-agent:0.4.0-rc.1", pre["agent_image_tags"])

    def test_ref_and_commit_must_match(self):
        with self.assertRaises(ValueError):
            self.run_meta(GITHUB_REF="refs/tags/v0.4.0", INPUT_TAG="v0.4.0-rc.1")
        self.refs["b" * 40 + "^{commit}"] = "c" * 40
        with self.assertRaises(ValueError):
            self.run_meta(INPUT_TAG="v0.4.0")
        with self.assertRaises(KeyError):
            self.run_meta(INPUT_TAG="v0.5.0")
        self.refs["HEAD^{commit}"] = "d" * 40
        with self.assertRaises(ValueError):
            self.run_meta()

    def test_invalid_before_resolving_tag(self):
        for tag in ("1.2.3", "v01.2.3", "v1.2.3-rc.01", "v1.2.3-a..b", "v1.2.3+meta",
                    "v1.2.3-" + "a" * 123, "v1.2.3\n", "v1.2.3-$(x)", "v1.2.3;echo"):
            with self.subTest(tag=tag), self.assertRaises(ValueError):
                self.run_meta(INPUT_TAG=tag)


if __name__ == "__main__":
    unittest.main()
