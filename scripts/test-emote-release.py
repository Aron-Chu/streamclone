import copy
import runpy
import unittest
from pathlib import Path

describe = runpy.run_path(str(Path(__file__).with_name("emote-release.py")))["describe"]


class EmoteRelease(unittest.TestCase):
    def setUp(self):
        self.digests = ["sha256:" + c * 64 for c in "abcde"]
        index, platform, evidence, sbom, provenance = self.digests
        self.objects = {
            index: {"manifests": [
                {"digest": platform, "platform": {"os": "linux", "architecture": "amd64"}},
                {"digest": evidence, "platform": {"os": "unknown"}, "annotations": {
                    "vnd.docker.reference.type": "attestation-manifest",
                    "vnd.docker.reference.digest": platform}}]},
            evidence: {"layers": [
                {"digest": sbom, "mediaType": "application/vnd.in-toto+json",
                 "annotations": {"in-toto.io/predicate-type": "https://spdx.dev/Document"}},
                {"digest": provenance, "mediaType": "application/vnd.in-toto+json",
                 "annotations": {"in-toto.io/predicate-type": "https://slsa.dev/provenance/v1"}}]}}

    def release(self):
        return describe(self.digests[0], "f" * 40, "a" * 64, self.objects.__getitem__)

    def test_attestation_must_belong_to_the_runnable_image(self):
        self.assertEqual(self.release()["provenance"], self.digests[4])
        self.objects[self.digests[0]]["manifests"][1]["annotations"]["vnd.docker.reference.digest"] = self.digests[0]
        with self.assertRaises(ValueError):
            self.release()

    def test_missing_or_duplicate_evidence(self):
        layers = self.objects[self.digests[2]]["layers"]
        sbom = copy.deepcopy(layers[0])
        layers.pop()
        with self.assertRaises(ValueError):
            self.release()
        layers.append(sbom)
        with self.assertRaises(ValueError):
            self.release()


if __name__ == "__main__":
    unittest.main()
