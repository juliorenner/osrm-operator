"""MkDocs hook for the documentation site.

The pages under docs/ link to files outside docs/ with relative paths, such as
../../internal/upgrade/handler.go or ../charts/chart/README.md. Those links work
on GitHub, where docs/ is read in place, but the site has no such files, so
MkDocs would report them as broken.

This hook rewrites only those links, at build time, to the same file on GitHub.
The Markdown files keep their relative links, so docs/ stays readable on GitHub.
A link out of docs/ to a path that does not exist is reported as a warning, so the
strict build fails on it.
"""

import logging
import os
import re

log = logging.getLogger("mkdocs.hooks.github_links")

REPO_URL = "https://github.com/juliorenner/osrm-operator"
BRANCH = "main"

# An inline Markdown link target: ](target) or ](target#anchor).
LINK = re.compile(r"\]\((?P<target>[^)\s#]+)(?P<anchor>#[^)\s]*)?\)")


def _is_relative(target):
    return not re.match(r"^[a-zA-Z][a-zA-Z0-9+.-]*:", target) and not target.startswith("/")


def on_page_markdown(markdown, page, config, files):
    docs_dir = os.path.abspath(config["docs_dir"])
    repo_root = os.path.dirname(docs_dir)
    page_dir = os.path.dirname(os.path.join(docs_dir, page.file.src_path))

    def rewrite(match):
        target = match.group("target")
        if not _is_relative(target):
            return match.group(0)
        resolved = os.path.normpath(os.path.join(page_dir, target))
        inside_docs = resolved == docs_dir or resolved.startswith(docs_dir + os.sep)
        if inside_docs:
            return match.group(0)
        if not os.path.exists(resolved):
            log.warning("Doc file '%s' links to '%s', which does not exist", page.file.src_path, target)
            return match.group(0)
        kind = "tree" if os.path.isdir(resolved) else "blob"
        path = os.path.relpath(resolved, repo_root).replace(os.sep, "/")
        anchor = match.group("anchor") or ""
        return f"]({REPO_URL}/{kind}/{BRANCH}/{path}{anchor})"

    return LINK.sub(rewrite, markdown)
