"""Bundle the Wiki Markdown for opening index.html directly."""

import json
import posixpath
import re
from pathlib import Path
from tempfile import NamedTemporaryFile
from urllib.parse import unquote, urlsplit

WIKI_ROOT = Path(__file__).resolve().parents[1] / "docs" / "wiki"


def wiki_file(name):
    path = WIKI_ROOT / name
    if (
        WIKI_ROOT not in path.parents
        or path.name.casefold() == "agents.md"
        or path.resolve() != path
    ):
        raise ValueError(f"Invalid Wiki path: {name}")
    return path


def sidebar_pages(sidebar):
    links = re.finditer(r"(?<![!\\])\[(?:\\.|[^\[\]\\]|\[[^\]\n]*\])*\]\(\s*", sidebar)
    for link in links:
        destination = sidebar[link.end():]
        enclosed = re.match(r"<([^<>\n]*)>", destination)
        if enclosed:
            target = enclosed[1]
        else:
            target = re.match(r"\S*", destination)[0]
            depth = 0
            for token in re.finditer(r"\\.|[()]", target):
                if token[0] == "(":
                    depth += 1
                elif token[0] == ")":
                    if depth == 0:
                        target = target[:token.start()]
                        break
                    depth -= 1

        target = re.sub(r"\\([()<>])", r"\1", target)
        try:
            url = urlsplit(target)
            if url.scheme or url.netloc:
                continue
            path = unquote(url.path, errors="strict")
            if path == "/":
                name = "README.md"
            elif path.endswith(".md") and "\\" not in path:
                name = posixpath.normpath(path.lstrip("/"))
            else:
                raise ValueError("Expected a Wiki Markdown page")
            wiki_file(name)
        except (OSError, ValueError) as error:
            raise ValueError(f"Invalid Wiki sidebar link: {target!r}") from error
        yield name


def build_offline_pages():
    sidebar = wiki_file("_sidebar.md").read_bytes().decode("utf-8")
    names = dict.fromkeys(("README.md", "_sidebar.md", "_404.md", *sidebar_pages(sidebar)))
    pages = {"_sidebar.md": sidebar}
    for name in names:
        if name not in pages:
            pages[name] = wiki_file(name).read_bytes().decode("utf-8")

    output = wiki_file("assets/offline-pages.js")
    payload = json.dumps(pages, ensure_ascii=False, indent=2)
    content = (
        "// Generated from Wiki Markdown by scripts/build_wiki_offline.py.\n"
        "if (location.protocol === 'file:') {\n"
        f"  useOfflinePages({payload});\n"
        "}\n"
    ).encode("utf-8")
    if not output.is_file() or output.read_bytes() != content:
        temporary = NamedTemporaryFile(dir=output.parent, delete=False)
        pending = Path(temporary.name)
        try:
            with temporary:
                temporary.write(content)
            pending.replace(output)
        finally:
            pending.unlink(missing_ok=True)
    return tuple(names)


if __name__ == "__main__":
    print(f"Bundled {len(build_offline_pages())} Wiki Markdown files.")
