"""Check navigable documentation, not exact human prose or implementation text."""
from pathlib import Path
import re
import unittest
from urllib.parse import unquote, urlsplit

ROOT = Path(__file__).resolve().parents[3]
GUIDES = ("installation.md", "configuration.md", "usage.md", "agent-routing.md", "troubleshooting.md", "development.md", "OPERATIONS.md")


def links_outside_code(text):
    visible = []
    fenced = False
    for line in text.splitlines():
        if line.lstrip().startswith("```"):
            fenced = not fenced
        elif not fenced:
            visible.append(line)
    return re.findall(r"(?<!!)\[[^\]\n]*\]\(([^\s)]+)\)", "\n".join(visible))


class DocumentationTests(unittest.TestCase):
    def test_readme_links_documentation_index(self):
        self.assertIn("docs/README.md", links_outside_code((ROOT / "README.md").read_text()))

    def test_index_reaches_operator_guides(self):
        index = ROOT / "docs/README.md"
        self.assertTrue(index.is_file(), "documentation index is missing")
        linked = links_outside_code(index.read_text())
        for name in GUIDES:
            self.assertIn(name, linked)
            self.assertTrue((ROOT / "docs" / name).is_file(), name)

    def test_new_documentation_links_and_code_fences(self):
        paths = [ROOT / "docs/README.md"] + [ROOT / "docs" / name for name in GUIDES if name != "OPERATIONS.md"]
        paths += [ROOT / "tools/macos-setup/README.md"]
        for path in paths:
            with self.subTest(document=path.name):
                self.assertTrue(path.is_file(), str(path))
                text = path.read_text()
                self.assertEqual(sum(line.lstrip().startswith("```") for line in text.splitlines()) % 2, 0, "unclosed code fence")
                for link in links_outside_code(text):
                    parsed = urlsplit(link)
                    if parsed.scheme or parsed.netloc or not parsed.path:
                        continue
                    target = (path.parent / unquote(parsed.path)).resolve()
                    self.assertTrue(target.is_relative_to(ROOT), link)
                    self.assertTrue(target.exists(), link)


if __name__ == "__main__":
    unittest.main()
