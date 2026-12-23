#!/usr/bin/env python3
"""Build a small, hash-verified Windows app delta from the pinned 0.7.13 baseline."""
import argparse
import hashlib
import json
import pathlib
import stat
import zipfile
import bsdiff4

BASE = "f6eee6dc823beb818876955c75da1c77380329d57a360ce3546d9312e1b77f86"
MAX_BUNDLE = 2 * 1024 * 1024

def sha(data):
    return hashlib.sha256(data).hexdigest()

def safe_name(name):
    p = pathlib.PurePosixPath(name)
    if not p.parts or p.is_absolute() or any(
        x in (".", "..") or ":" in x or "\\\\" in x or
        x.rstrip(" .") != x or pathlib.PureWindowsPath(x).is_reserved()
        for x in p.parts
    ):
        raise ValueError("unsafe archive path: " + name)
    return name

def files(path):
    out = {}
    roots = set()
    with zipfile.ZipFile(path) as z:
        for info in z.infolist():
            kind = stat.S_IFMT((info.external_attr >> 16) & 0xffff)
            if kind not in (0, stat.S_IFREG, stat.S_IFDIR):
                raise ValueError("non-regular archive entry: " + info.filename)
            if info.is_dir():
                continue
            safe_name(info.filename)
            parts = pathlib.PurePosixPath(info.filename).parts
            if len(parts) < 2:
                raise ValueError("expected one top-level folder")
            roots.add(parts[0])
            name = "/".join(parts[1:])
            safe_name(name)
            key = name.casefold()
            if key in out:
                raise ValueError("duplicate/case-colliding path: " + name)
            out[key] = (name, z.read(info))
    if len(roots) != 1:
        raise ValueError("archive must contain exactly one top-level folder")
    return {name: data for name, data in out.values()}

def main():
    p = argparse.ArgumentParser()
    p.add_argument("baseline", type=pathlib.Path)
    p.add_argument("target", type=pathlib.Path)
    p.add_argument("output", type=pathlib.Path)
    args = p.parse_args()
    if sha(args.baseline.read_bytes()) != BASE:
        raise ValueError("baseline SHA-256 mismatch")
    old, new = files(args.baseline), files(args.target)
    if set(old) != set(new):
        raise ValueError("file layout changed; delta migration is required")
    rows, patches = [], {}
    for index, name in enumerate(sorted(old)):
        before, after = old[name], new[name]
        row = {"path": name, "old_sha256": sha(before), "new_sha256": sha(after),
               "target_bytes": len(after)}
        if before == after:
            row["mode"] = "unchanged"
        else:
            patch_name = "patch/%04d.bsdiff" % index
            patch = bsdiff4.diff(before, after)
            row.update(mode="delta", patch=patch_name, patch_sha256=sha(patch))
            patches[patch_name] = patch
        rows.append(row)
    report = json.dumps({"format": 1, "files": rows}, sort_keys=True,
                        separators=(",", ":")).encode()
    args.output.parent.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(args.output, "w", compression=zipfile.ZIP_DEFLATED,
                         compresslevel=9) as z:
        z.writestr("report.json", report)
        for name, data in patches.items():
            z.writestr(name, data)
    size = args.output.stat().st_size
    if size > MAX_BUNDLE:
        args.output.unlink(missing_ok=True)
        raise ValueError("delta is %d bytes, above the 2 MiB safe transfer cap" % size)
    print("DELTA VERIFIED inputs=%d changed=%d bytes=%d sha256=%s" %
          (len(rows), len(patches), size, sha(args.output.read_bytes())))

if __name__ == "__main__":
    main()
