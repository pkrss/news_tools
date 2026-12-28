#!/usr/bin/env python3
"""Convert legacy non-zip Stanza .pt checkpoints in Argos packages to zip format."""
from __future__ import annotations

import os
import sys
from typing import Optional

ZIP_MAGIC = b"PK\x03\x04"


def is_zip_checkpoint(path: str) -> bool:
    try:
        with open(path, "rb") as f:
            return f.read(4) == ZIP_MAGIC
    except OSError:
        return True


def default_packages_dir() -> str:
    return os.getenv(
        "ARGOS_PACKAGES_DIR",
        os.path.join(os.path.expanduser("~"), ".local", "share", "argos-translate", "packages"),
    )


def upgrade(root: str, dry_run: bool = False) -> tuple[int, int]:
    try:
        import torch
    except Exception as e:
        print(f"torch unavailable: {e}", file=sys.stderr)
        return 0, 0

    converted = failed = 0
    if not os.path.isdir(root):
        print(f"directory not found: {root}", file=sys.stderr)
        return 0, 0

    for dirpath, _, filenames in os.walk(root):
        for name in sorted(filenames):
            if not name.endswith(".pt"):
                continue
            path = os.path.join(dirpath, name)
            if is_zip_checkpoint(path):
                print(f"skip (already zip): {path}")
                continue
            if dry_run:
                print(f"would convert: {path}")
                converted += 1
                continue
            tmp = path + ".tmp"
            try:
                obj = torch.load(path, map_location="cpu", weights_only=False)
                torch.save(obj, tmp)
                os.replace(tmp, path)
                converted += 1
                print(f"converted: {path}")
            except Exception as e:
                failed += 1
                print(f"failed: {path}: {e}", file=sys.stderr)
                try:
                    if os.path.exists(tmp):
                        os.remove(tmp)
                except OSError:
                    pass
    return converted, failed


def main() -> int:
    args = [a for a in sys.argv[1:] if a != "--dry-run"]
    dry_run = "--dry-run" in sys.argv[1:]
    root = args[0] if args else default_packages_dir()
    converted, failed = upgrade(root, dry_run=dry_run)
    action = "would convert" if dry_run else "converted"
    print(f"{action}: {converted}, failed: {failed}")
    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
