#!/usr/bin/env python3
"""Assemble the pinned scanner's third-party notices from verified build inputs."""

import argparse
import hashlib
import io
import json
from pathlib import Path, PurePosixPath
import tarfile
import tomllib


SOURCE = Path(__file__).resolve().parent
TEXT_LIMIT = 1 << 20


def read_input(path, limit, expected=None):
    with path.open("rb") as stream:
        body = stream.read(limit + 1)
    if not body or len(body) > limit:
        raise ValueError(f"invalid notice input size for {path.name}")
    if expected is not None and hashlib.sha256(body).hexdigest() != expected:
        raise ValueError(f"notice input digest mismatch for {path.name}")
    return body


def add_text(texts, title, data):
    digest = hashlib.sha256(data).hexdigest()
    _, titles = texts.setdefault(digest, (data, []))
    titles.append(title)


def crate_notices(crate_path, entry, extra, texts):
    crate = f"{entry['name']}-{entry['version']}"
    with tarfile.open(fileobj=io.BytesIO(read_input(crate_path, 32 << 20, entry["checksum"])), mode="r:gz") as archive:
        metadata = archive.extractfile(f"{crate}/Cargo.toml")
        package = tomllib.loads(metadata.read(TEXT_LIMIT).decode())["package"]
        expression = package.get("license") or package.get("license-file")
        if not expression:
            raise ValueError(f"no license declaration in {crate}")
        notice_count = 0
        for member in sorted(archive, key=lambda item: item.name):
            leaf = PurePosixPath(member.name).name.upper()
            if not leaf.startswith(("LICENSE", "LICENCE", "COPYRIGHT", "NOTICE", "COPYING")):
                continue
            if not member.isfile() or not 0 < member.size <= TEXT_LIMIT:
                raise ValueError(f"invalid license entry in {crate}")
            add_text(texts, member.name, archive.extractfile(member).read())
            notice_count += 1
        if extra is not None:
            add_text(texts, f"{crate} ({extra[0]})", extra[1])
            notice_count += 1
        if notice_count == 0:
            raise ValueError(f"no license text for {crate}")
        return expression


def build_notice(work):
    inputs = json.loads((SOURCE / "release-inputs.json").read_text())
    texts = {}
    supplemental = {}
    for leaf, item in inputs["supplemental_notices"].items():
        data = read_input(work / "download" / leaf, TEXT_LIMIT, item["sha256"])
        for crate in item["crates"]:
            supplemental[crate] = (item["url"], data)

    inventory = []
    lock = tomllib.loads((SOURCE / "Cargo.lock").read_text())
    for entry in sorted(lock["package"], key=lambda item: (item["name"], item["version"])):
        if "source" not in entry:
            continue
        crate = f"{entry['name']}-{entry['version']}"
        matches = tuple((work / "cargo/registry/cache").glob(f"*/{crate}.crate"))
        if len(matches) != 1:
            raise ValueError(f"missing or ambiguous registry archive for {crate}")
        expression = crate_notices(matches[0], entry, supplemental.pop(crate, None), texts)
        inventory.append(f"{entry['name']} {entry['version']} | {expression} | SHA-256 {entry['checksum']}")
    if supplemental:
        raise ValueError("supplemental notice does not match the scanner dependency lock")

    sdk = f"rust-std-{inputs['rust_release']}-{inputs['target']}"
    for leaf in ("COPYRIGHT", "LICENSE-APACHE", "LICENSE-MIT"):
        add_text(texts, f"{sdk}/{leaf}", read_input(work / sdk / leaf, TEXT_LIMIT))
    for name, digest in sorted(inputs["native_notices"].items()):
        add_text(texts, name, read_input(Path(name), TEXT_LIMIT, digest))

    libc = inputs["ubuntu_build_packages"]["libc6-dev"]
    lines = [
        "Heliopause source scanner third-party notices",
        "",
        f"The scanner is statically linked with the Ubuntu GNU C Library {libc}.",
        "The GNU LGPL license and Ubuntu copyright file are reproduced below.",
        "The release asset source-scanner-relink-linux-amd64.tar.gz contains the corresponding",
        "GNU C Library source and the scanner's relocatable object files. Extract it, then run",
        "python3 relink.py replay --rust-sdk /path/to/rust-sdk --output ./haa-source-scanner",
        "with the SDK and Ubuntu build packages in release-inputs.json. To relink with a modified",
        "GNU C Library, add --libc-directory /path/to/libraries.",
        "The corresponding GNU C Library materials are identified by the following SHA-256 digests.",
    ]
    glibc_url = f"https://snapshot.ubuntu.com/ubuntu/{inputs['ubuntu_snapshot']}/{inputs['glibc_source']['directory']}"
    for leaf, digest in sorted(inputs["glibc_source"]["files"].items()):
        read_input(work / "download" / leaf, 32 << 20, digest)
        lines.append(f"{digest}  {glibc_url}/{leaf}")
    lines += ["", "Locked registry source inventory", *inventory, "", "License and copyright texts"]
    notice = io.BytesIO()
    notice.write(("\n".join(lines) + "\n").encode())
    for data, titles in sorted(texts.values(), key=lambda item: item[1][0]):
        notice.write(("\n----- " + " | ".join(titles) + " -----\n").encode())
        notice.write(data)
        notice.write(b"\n")
    return notice.getvalue()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--work", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    try:
        body = build_notice(args.work)
        with args.output.open("xb") as output:
            output.write(body)
    except (OSError, ValueError, KeyError, tarfile.TarError) as error:
        raise SystemExit(str(error))
