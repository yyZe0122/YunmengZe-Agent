"""Serve the project Wiki on loopback using only the Python standard library."""

import argparse
import os
import posixpath
import stat
import webbrowser
from contextlib import ExitStack
from functools import partial
from http import HTTPStatus
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import unquote, urlsplit

from build_wiki_offline import WIKI_ROOT, build_offline_pages, wiki_file

SITE_FILES = (
    "index.html",
    "assets/docsify.min.js",
    "assets/search.min.js",
    "assets/docsify-core.min.css",
    "assets/docsify-LICENSE.txt",
    "assets/dependencies.json",
    "assets/README.md",
    "assets/site.css",
    "assets/offline-pages.js",
)


class WikiHandler(SimpleHTTPRequestHandler):
    extensions_map = {
        **SimpleHTTPRequestHandler.extensions_map,
        ".md": "text/markdown; charset=utf-8",
    }

    def __init__(self, *args, files, **kwargs):
        self.files = files
        super().__init__(*args, directory=WIKI_ROOT, **kwargs)

    def send_head(self):
        with ExitStack() as cleanup:
            try:
                requested = unquote(urlsplit(self.path).path, errors="strict")
                if requested == "/":
                    name = "index.html"
                elif requested.endswith("/"):
                    return self.send_error(HTTPStatus.NOT_FOUND)
                else:
                    name = posixpath.normpath(requested.lstrip("/"))
                if name not in self.files:
                    return self.send_error(HTTPStatus.NOT_FOUND)
                path = wiki_file(name)
                page = cleanup.enter_context(open(path, "rb"))
                info = os.fstat(page.fileno())
            except (OSError, ValueError):
                return self.send_error(HTTPStatus.NOT_FOUND)
            if not stat.S_ISREG(info.st_mode):
                return self.send_error(HTTPStatus.NOT_FOUND)

            self.send_response(HTTPStatus.OK)
            self.send_header("Content-Type", self.guess_type(name))
            self.send_header("Content-Length", str(info.st_size))
            self.send_header("Last-Modified", self.date_time_string(info.st_mtime))
            self.end_headers()
            cleanup.pop_all()  # do_GET and do_HEAD close the response file.
            return page

    def list_directory(self, path):
        return self.send_error(HTTPStatus.NOT_FOUND)

    def end_headers(self):
        self.send_header("Cache-Control", "no-store")
        super().end_headers()


def main():
    parser = argparse.ArgumentParser(description="Serve the current project Wiki locally.")
    parser.add_argument("--port", type=int, default=8765)
    parser.add_argument("--open", action="store_true", help="Open the default browser.")
    args = parser.parse_args()

    files = frozenset((*SITE_FILES, *build_offline_pages()))
    handler = partial(WikiHandler, files=files)
    with ThreadingHTTPServer(("127.0.0.1", args.port), handler) as server:
        url = f"http://127.0.0.1:{server.server_port}/"
        print(f"Wiki: {url}", flush=True)
        print("Press Ctrl+C to stop.", flush=True)
        if args.open:
            webbrowser.open(url)
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            pass


if __name__ == "__main__":
    main()
