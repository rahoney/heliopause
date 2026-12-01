#!/usr/bin/env python3
"""Prepare an offline scanner source tree with the pinned TypeScript grammar corrections."""

import argparse
import gzip
import hashlib
import io
import json
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import tomllib


GRAMMAR = "tree-sitter-typescript-0.23.2"
PROFILE = "npm-source-rules-v1/ast-grep-0.51.3/ts-grammar-1"


def verified_input(path, expected, limit):
    with path.open("rb") as stream:
        data = stream.read(limit + 1)
    if len(data) > limit or hashlib.sha256(data).hexdigest() != expected:
        raise ValueError(f"input digest mismatch or size limit for {path.name}")
    return data


def correct_grammar(path):
    grammar = json.loads(path.read_text())
    rules = grammar["rules"]
    query = rules["index_type_query"]["members"]
    member_name = "_type_query_member_expression_in_type_annotation"
    member = rules[member_name]["members"]

    def symbol(name):
        return {"type": "SYMBOL", "name": name}

    if query[1] != symbol("primary_type") or len(member) != 3 or [member_name] in grammar["conflicts"]:
        raise ValueError("unexpected pinned TypeScript grammar")
    # Upstream PR 365 permits generic arguments on import() type members.
    grammar["conflicts"].append([member_name])
    member.append({"type": "CHOICE", "members": [symbol("type_arguments"), {"type": "BLANK"}]})
    # readonly types belong to the operand of keyof as well as plain types.
    query[1] = {"type": "CHOICE", "members": [query[1], symbol("readonly_type")]}
    path.write_text(json.dumps(grammar, indent=2) + "\n")


def prepare(crate, generator, output):
    source = Path(__file__).resolve().parent
    lock = (source / "Cargo.lock").read_text()
    [pinned] = [p for p in tomllib.loads(lock)["package"] if p["name"] == "tree-sitter-typescript"]
    if f"{pinned['name']}-{pinned['version']}" != GRAMMAR:
        raise ValueError("unexpected TypeScript crate lock")
    crate_bytes = verified_input(crate, pinned["checksum"], 8 << 20)
    inputs = json.loads((source / "release-inputs.json").read_text())
    generator_bytes = verified_input(generator, inputs["typescript_generator"]["sha256"], 32 << 20)
    output.mkdir(mode=0o700)
    shutil.copytree(source / "src", output / "src")
    for name in ("Cargo.toml", "rust-toolchain.toml"):
        shutil.copyfile(source / name, output / name)

    with tarfile.open(fileobj=io.BytesIO(crate_bytes), mode="r:gz") as archive:
        archive.extractall(output, filter="data")
    executable = output / "tree-sitter"
    with gzip.GzipFile(fileobj=io.BytesIO(generator_bytes), mode="rb") as compressed, executable.open("xb") as dest:
        shutil.copyfileobj(compressed, dest)
    executable.chmod(0o500)
    grammar = output / GRAMMAR
    # The build runs under a numeric UID that may have no passwd entry.
    with tempfile.TemporaryDirectory(prefix=".generator-home-", dir=output) as home:
        for dialect in ("typescript", "tsx"):
            directory = grammar / dialect
            correct_grammar(directory / "src/grammar.json")
            subprocess.run(
                [executable, "generate", "--abi", "14", "src/grammar.json"],
                cwd=directory,
                env={"HOME": home, "LANG": "C", "LC_ALL": "C"},
                stdin=subprocess.DEVNULL,
                check=True,
            )
    executable.unlink()

    # Only the corrected TS crate changes source. All transitive package
    # versions and registry checksums remain the checked-in Cargo.lock values.
    registry = (
        f'name = "{pinned["name"]}"\nversion = "{pinned["version"]}"\n'
        f'source = "{pinned["source"]}"\nchecksum = "{pinned["checksum"]}"\n'
    )
    if lock.count(registry) != 1:
        raise ValueError("unexpected pinned TypeScript lock entry")
    (output / "Cargo.lock").write_text(lock.replace(registry, "\n".join(registry.splitlines()[:2]) + "\n"))
    (output / ".cargo").mkdir()
    (output / ".cargo/config.toml").write_text(
        f'[patch.crates-io]\ntree-sitter-typescript = {{ path = "{GRAMMAR}" }}\n'
        f'[env]\nHELOX_SOURCE_GRAMMAR_PROFILE = {{ value = "{PROFILE}", force = true }}\n'
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--crate", type=Path, required=True)
    parser.add_argument("--generator", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    try:
        prepare(args.crate.resolve(), args.generator.resolve(), args.output.resolve())
    except (ValueError, OSError, subprocess.CalledProcessError) as exc:
        raise SystemExit(str(exc))
