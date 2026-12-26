import json
import unittest
from unittest.mock import call, patch

from publish import load_release


class DraftReleaseTests(unittest.TestCase):
    def test_draft_is_read_by_release_id(self) -> None:
        endpoint = "https://api.github.com/repos/example/tether/releases/123"
        document = {"id": 123, "draft": True, "assets": []}
        with patch("publish.run", side_effect=[endpoint, json.dumps(document)]) as command:
            self.assertEqual(load_release("example/tether", "v1"), document)
            self.assertEqual(command.call_args_list, [
                call("gh", "release", "view", "v1", "--repo", "example/tether", "--json", "apiUrl", "--jq", ".apiUrl"),
                call("gh", "api", endpoint),
            ])

    def test_unexpected_release_endpoint_rejected(self) -> None:
        with patch("publish.run", return_value="https://example.invalid/releases/123"), self.assertRaises(ValueError):
            load_release("example/tether", "v1")


if __name__ == "__main__":
    unittest.main()
