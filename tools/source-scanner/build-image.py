#!/usr/bin/env python3
"""Build or verify the single-worker Docker archive for the S04 scanner."""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import struct
import tarfile
import tempfile


WORKER = "haa-source-scanner"
WORKER_LIMIT = 16 << 20
ARCHIVE_LIMIT = WORKER_LIMIT + (64 << 10)
ELF_HEADER = struct.Struct("<16sHHIQQQIHHHHHH")
ELF_PROGRAM = struct.Struct("<IIQQQQQQ")
ELF_DYNAMIC = struct.Struct("<qQ")


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def json_bytes(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


def validate_worker(worker):
    if not ELF_HEADER.size <= len(worker) <= WORKER_LIMIT:
        raise ValueError("source scanner worker size is invalid")
    fields = ELF_HEADER.unpack_from(worker)
    ident, kind, machine, version, entry, program_offset = fields[:6]
    program_size, program_count = fields[9:11]
    if (ident[:7] != b"\x7fELF\x02\x01\x01" or kind not in (2, 3) or machine != 62 or version != 1 or not entry
            or program_size != ELF_PROGRAM.size or not 1 <= program_count <= 128
            or program_offset < ELF_HEADER.size or program_offset + program_size * program_count > len(worker)):
        raise ValueError("source scanner worker must be a Linux amd64 executable")
    executable_entry = False
    for index in range(program_count):
        program, flags, offset, address, _, size, *_ = ELF_PROGRAM.unpack_from(
            worker, program_offset + index * program_size
        )
        if program == 1:  # PT_LOAD
            if offset + size > len(worker):
                raise ValueError("source scanner worker has a truncated load segment")
            if flags & 1 and address <= entry < address + size:
                executable_entry = True
        if program == 3:  # PT_INTERP
            raise ValueError("source scanner worker has an ELF interpreter")
        if program != 2:  # PT_DYNAMIC
            continue
        if not size or offset + size > len(worker) or size % ELF_DYNAMIC.size:
            raise ValueError("source scanner worker has invalid dynamic metadata")
        for position in range(offset, offset + size, ELF_DYNAMIC.size):
            tag, _ = ELF_DYNAMIC.unpack_from(worker, position)
            if tag == 1:  # DT_NEEDED
                raise ValueError("source scanner worker needs a shared library")
            if tag == 0:  # DT_NULL
                break
        else:
            raise ValueError("source scanner worker lacks a dynamic table terminator")
    if not executable_entry:
        raise ValueError("source scanner worker lacks a file-backed executable entry")


def tar_bytes(entries):
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode="w", format=tarfile.USTAR_FORMAT) as archive:
        for name, data, mode in entries:
            entry = tarfile.TarInfo(name)
            entry.size = len(data)
            entry.mode = mode
            archive.addfile(entry, io.BytesIO(data))
    return stream.getvalue()


def build(worker):
    validate_worker(worker)
    layer = tar_bytes([(WORKER, worker, 0o555)])
    config = json_bytes({
        "architecture": "amd64",
        "os": "linux",
        "config": {
            "Entrypoint": ["/" + WORKER],
            "Env": ["LANG=C", "LC_ALL=C"],
            "User": "1000:1000",
            "WorkingDir": "/",
        },
        "history": [{"created_by": "Heliopause source scanner"}],
        "rootfs": {"type": "layers", "diff_ids": [digest(layer)]},
    })
    config_name = digest(config).removeprefix("sha256:") + ".json"
    layer_name = digest(layer).removeprefix("sha256:") + "/layer.tar"
    manifest = json_bytes([{"Config": config_name, "RepoTags": None, "Layers": [layer_name]}])
    archive = tar_bytes([
        (config_name, config, 0o644),
        (layer_name, layer, 0o644),
        ("manifest.json", manifest, 0o644),
    ])
    return archive, {
        "archive": digest(archive),
        "config": digest(config),
        "layer_diff_id": digest(layer),
        "platform": "linux/amd64",
        "worker": digest(worker),
    }


def verify(archive, expected):
    if digest(archive) != expected:
        raise ValueError("source scanner archive differs from the expected digest")
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:") as image:
        members = image.getmembers()
        if len(members) != 3 or any(not entry.isfile() for entry in members):
            raise ValueError("source scanner archive has invalid entries")
        layer = image.extractfile(members[1]).read()
    with tarfile.open(fileobj=io.BytesIO(layer), mode="r:") as rootfs:
        members = rootfs.getmembers()
        if len(members) != 1 or members[0].name != WORKER or not members[0].isfile():
            raise ValueError("source scanner image must contain only its regular worker")
        worker = rootfs.extractfile(members[0]).read()
    canonical, identity = build(worker)
    if canonical != archive:
        raise ValueError("source scanner archive differs from the canonical image layout")
    return identity


def read_bounded(path, limit):
    with path.open("rb") as stream:
        data = stream.read(limit + 1)
    if len(data) > limit:
        raise ValueError("source scanner input exceeds its size bound")
    return data


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sources = parser.add_mutually_exclusive_group(required=True)
    sources.add_argument("--worker", type=Path)
    sources.add_argument("--verify", type=Path)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--expected-archive")
    args = parser.parse_args()
    if args.worker:
        if not args.output or args.expected_archive:
            parser.error("--worker requires --output")
        archive, identity = build(read_bounded(args.worker, WORKER_LIMIT))
        with tempfile.NamedTemporaryFile(dir=args.output.parent, prefix=".source-scanner-") as staged:
            staged.write(archive)
            staged.flush()
            os.fsync(staged.fileno())
            os.link(staged.name, args.output)
    else:
        if args.output or not re.fullmatch(r"sha256:[0-9a-f]{64}", args.expected_archive or ""):
            parser.error("--verify requires the trusted --expected-archive digest")
        identity = verify(read_bounded(args.verify, ARCHIVE_LIMIT), args.expected_archive)
    print(json_bytes(identity).decode())


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, tarfile.TarError) as exc:
        raise SystemExit(str(exc))
