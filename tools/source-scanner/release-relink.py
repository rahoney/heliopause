#!/usr/bin/env python3
"""Capture and replay the pinned Linux amd64 scanner's static link."""

import argparse
import gzip
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import sys
import tarfile


TARGET = "x86_64-unknown-linux-gnu"
SOURCE = Path(__file__).resolve()
OBJECT = re.compile(r"objects/[0-9]{3}\.(?:o|a|rlib)")
LINK_OPTIONS = {
    "-m64", "-Wl,--as-needed", "-Wl,-Bstatic", "-lutil", "-lrt", "-lpthread",
    "-lm", "-ldl", "-lc", "-lgcc_eh", "-lgcc", "-Wl,-Bdynamic", "-fuse-ld=lld",
    "-Wl,--eh-frame-hdr", "-Wl,-z,noexecstack", "-Wl,--gc-sections", "-static-pie",
    "-Wl,-z,relro,-z,now", "-Wl,-O1", "-Wl,--strip-all", "-nodefaultlibs",
}


def capture(work, arguments):
    directory = work / "relink"
    objects = directory / "objects"
    objects.mkdir(parents=True)
    linker = f"-B{work}/sdk/lib/rustlib/{TARGET}/bin/gcc-ld"
    if arguments.count(linker) != 1 or arguments.count("-o") != 1 or "-static-pie" not in arguments:
        raise ValueError("unexpected scanner linker invocation")
    recipe = []
    inputs = iter(arguments)
    for argument in inputs:
        if argument == "-L":
            if not Path(next(inputs)).is_relative_to(work):
                raise ValueError("unexpected external scanner library path")
        elif argument == "-o":
            next(inputs)
        elif argument != linker:
            source = Path(argument)
            if source.suffix in {".o", ".rlib", ".a"} and source.is_absolute():
                if not source.is_relative_to(work) or not source.is_file():
                    raise ValueError("unexpected external scanner link input")
                name = f"{len(recipe):03d}{source.suffix}"
                saved = objects / name
                shutil.copyfile(source, saved)
                if source.suffix == ".rlib":
                    # The native linker uses the archived objects. Rust compiler metadata
                    # can differ across otherwise byte-identical scanner builds.
                    subprocess.run(["/usr/bin/ar", "dD", saved, "lib.rmeta"], check=True)
                recipe.append(f"objects/{name}")
            elif argument in LINK_OPTIONS:
                recipe.append(argument)
            else:
                raise ValueError(f"unrecognized option in scanner linker invocation: {argument}")
    (directory / "link.json").write_text(json.dumps(recipe, indent=2) + "\n")
    os.execv("/usr/bin/cc", ["cc", *arguments])


def replay(directory, sdk, output, libc_directory=None):
    driver = sdk / "lib/rustlib" / TARGET / "bin/gcc-ld"
    if not (driver / "ld.lld").is_file() or os.path.lexists(output):
        raise ValueError("relink requires the pinned Rust SDK and a new output path")
    arguments = json.loads((directory / "link.json").read_text())
    command = ["/usr/bin/cc", f"-B{driver}"]
    if libc_directory:
        if not (libc_directory / "libc.a").is_file():
            raise ValueError("replacement library directory must contain libc.a")
        command.append(f"-L{libc_directory}")
    for arg in arguments:
        if OBJECT.fullmatch(arg):
            path = directory / PurePosixPath(arg)
            if not path.is_file() or path.is_symlink():
                raise ValueError("relink object is unavailable")
        elif arg not in LINK_OPTIONS:
            raise ValueError("unrecognized option in scanner linker recipe")
        command.append(arg)
    subprocess.run([*command, "-o", str(output)], cwd=directory, check=True)


def bundle(work, notice, output, worker):
    directory = work / "relink"
    reproduced = work / "replayed-scanner"
    replay(directory, work / "sdk", reproduced)
    if hashlib.sha256(reproduced.read_bytes()).digest() != hashlib.sha256(worker.read_bytes()).digest():
        raise ValueError("the relocatable link inputs did not reproduce the scanner")
    lock_path = SOURCE.with_name("release-inputs.json")
    locked_sources = json.loads(lock_path.read_text())["glibc_source"]["files"]
    files = {
        "NOTICE.txt": notice,
        "release-inputs.json": lock_path,
        "relink.py": SOURCE,
        "link.json": directory / "link.json",
    }
    for path in (directory / "objects").iterdir():
        files[f"objects/{path.name}"] = path
    for leaf in locked_sources:
        files[f"glibc-source/{leaf}"] = work / "download" / leaf
    with output.open("xb") as stream:
        with gzip.GzipFile(fileobj=stream, filename="", mode="wb", mtime=0) as compressed:
            with tarfile.open(fileobj=compressed, mode="w", format=tarfile.USTAR_FORMAT) as archive:
                for name, path in sorted(files.items()):
                    member = tarfile.TarInfo(name)
                    member.size = path.stat().st_size
                    member.mode = 0o444
                    with path.open("rb") as content:
                        archive.addfile(member, content)


if __name__ == "__main__":
    if len(sys.argv) > 2 and sys.argv[1] == "capture":
        capture(Path(sys.argv[2]), sys.argv[3:])
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    relink = commands.add_parser("replay")
    relink.add_argument("--directory", type=Path, default=SOURCE.parent)
    relink.add_argument("--rust-sdk", type=Path, required=True)
    relink.add_argument("--output", type=Path, required=True)
    relink.add_argument("--libc-directory", type=Path)
    pack = commands.add_parser("bundle")
    for name in ("work", "notice", "output", "worker"):
        pack.add_argument("--" + name, type=Path, required=True)
    args = parser.parse_args()
    try:
        if args.operation == "replay":
            replay(args.directory.resolve(), args.rust_sdk.resolve(), args.output.resolve(),
                   args.libc_directory.resolve() if args.libc_directory else None)
        else:
            bundle(args.work, args.notice, args.output, args.worker)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        raise SystemExit(str(error))
