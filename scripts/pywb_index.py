#!/usr/bin/env python3
"""Index WARC files into an existing pywb collection, as `wb-manager index`
does, with a workaround for a pywb indexing bug.

pywb's POST-body canonicalization crashes indexing for a whole WARC when a
POST record says Content-Type: application/json but its body is binary (e.g.
gzip-compressed): its error handler itself raises UnicodeDecodeError. Real
sites send such requests. This makes the JSON parse fail safely instead.

Usage (with pywb's Python): pywb_index.py <collections_dir> <collection> <warc>...
"""
import os
import sys

from pywb.warcserver.inputrequest import MethodQueryCanonicalizer

_original_json_parse = MethodQueryCanonicalizer.json_parse


def _safe_json_parse(self, query):
    try:
        return _original_json_parse(self, query)
    except Exception:
        return ""


MethodQueryCanonicalizer.json_parse = _safe_json_parse

from pywb.manager.manager import CollectionsManager  # noqa: E402 -- after the patch

if __name__ == "__main__":
    collections_dir, collection, *warcs = sys.argv[1:]
    os.chdir(collections_dir)
    manager = CollectionsManager(collection)
    manager.index_merge(warcs, manager.DEF_INDEX_FILE)
