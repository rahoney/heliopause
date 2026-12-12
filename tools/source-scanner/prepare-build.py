#!/usr/bin/env python3
"""Prepare an offline scanner source tree with the pinned grammar corrections."""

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


TYPESCRIPT_GRAMMAR = "tree-sitter-typescript-0.23.2"
PYTHON_GRAMMAR = "tree-sitter-python-0.25.0"
PYTHON_CORRECTED_SHA256 = "ef3d5b4bd1c011773ce9fe553b2f71a9c8292f5776bb3ccbf3c085382bfe7051"
PROFILE = "npm-source-rules-v2/ast-grep-0.51.3/ts-grammar-1"


def verified_input(path, expected, limit):
    with path.open("rb") as stream:
        data = stream.read(limit + 1)
    if len(data) > limit or hashlib.sha256(data).hexdigest() != expected:
        raise ValueError(f"input digest mismatch or size limit for {path.name}")
    return data


def symbol(name):
    return {"type": "SYMBOL", "name": name}


def correct_typescript_grammar(path):
    grammar = json.loads(path.read_text())
    rules = grammar["rules"]
    query = rules["index_type_query"]["members"]
    member_name = "_type_query_member_expression_in_type_annotation"
    member = rules[member_name]["members"]

    if query[1] != symbol("primary_type") or len(member) != 3 or [member_name] in grammar["conflicts"]:
        raise ValueError("unexpected pinned TypeScript grammar")
    # Upstream PR 365 permits generic arguments on import() type members.
    grammar["conflicts"].append([member_name])
    member.append({"type": "CHOICE", "members": [symbol("type_arguments"), {"type": "BLANK"}]})
    # readonly types belong to the operand of keyof as well as plain types.
    query[1] = {"type": "CHOICE", "members": [query[1], symbol("readonly_type")]}
    path.write_text(json.dumps(grammar, indent=2) + "\n")


def correct_python_grammar(path):
    grammar = json.loads(path.read_text())
    rules = grammar["rules"]
    first, rest = rules["expression_list"]["content"]["members"]
    following = rest["members"][1]["members"][0]["content"]["members"]
    primary = rules["primary_expression"]["members"]
    rule = "_starred_expression_list_item"
    if (
        first != symbol("expression") or following[1] != first
        or primary[-1]["type"] != "ALIAS" or primary[-1]["value"] != "list_splat"
        or rule in rules
    ):
        raise ValueError("unexpected pinned Python grammar")
    # Issue #355: a comma expression must accept starred values such as a
    # list literal. Excluding the splat alias from the operand keeps a bare
    # double star invalid without changing target patterns or nearby rules.
    element = {"type": "CHOICE", "members": [first, symbol(rule)]}
    rules["expression_list"]["content"]["members"][0] = element
    following[1] = element
    rules[rule] = {
        "type": "ALIAS",
        "named": True,
        "value": "list_splat",
        "content": {
            "type": "SEQ",
            "members": [{"type": "STRING", "value": "*"}, {"type": "CHOICE", "members": primary[:-1]}],
        },
    }
    grammar["conflicts"].append(["list_splat_pattern", rule])
    canonical = json.dumps(grammar, sort_keys=True, separators=(",", ":")).encode()
    if hashlib.sha256(canonical).hexdigest() != PYTHON_CORRECTED_SHA256:
        raise ValueError("unexpected corrected Python grammar digest")
    path.write_text(json.dumps(grammar, indent=2) + "\n")


def prepare(crate, python_crate, generator, output):
    source = Path(__file__).resolve().parent
    lock = (source / "Cargo.lock").read_text()
    packages = tomllib.loads(lock)["package"]
    crates = {}
    patches = {}
    for name, pinned_dir, archive_path in (
        ("tree-sitter-typescript", TYPESCRIPT_GRAMMAR, crate),
        ("tree-sitter-python", PYTHON_GRAMMAR, python_crate),
    ):
        [pinned] = [entry for entry in packages if entry["name"] == name]
        if f"{name}-{pinned['version']}" != pinned_dir:
            raise ValueError(f"unexpected {name} crate lock")
        crates[name] = verified_input(archive_path, pinned["checksum"], 8 << 20)
        patches[name] = pinned_dir
        # Only locally regenerated grammars change source. All other packages
        # retain the registry checksums and versions in the checked-in lock.
        package = f'name = "{name}"\nversion = "{pinned["version"]}"\n'
        registry = package + f'source = "{pinned["source"]}"\nchecksum = "{pinned["checksum"]}"\n'
        if lock.count(registry) != 1:
            raise ValueError(f"unexpected pinned {name} lock entry")
        lock = lock.replace(registry, package)
    inputs = json.loads((source / "release-inputs.json").read_text())
    generator_bytes = verified_input(generator, inputs["typescript_generator"]["sha256"], 32 << 20)
    output.mkdir(mode=0o700)
    shutil.copytree(source / "src", output / "src")
    for name in ("Cargo.toml", "rust-toolchain.toml"):
        shutil.copyfile(source / name, output / name)

    for crate_bytes in crates.values():
        with tarfile.open(fileobj=io.BytesIO(crate_bytes), mode="r:gz") as archive:
            archive.extractall(output, filter="data")
    executable = output / "tree-sitter"
    with gzip.GzipFile(fileobj=io.BytesIO(generator_bytes), mode="rb") as compressed, executable.open("xb") as dest:
        shutil.copyfileobj(compressed, dest)
    executable.chmod(0o500)
    # The build runs under a numeric UID that may have no passwd entry.
    with tempfile.TemporaryDirectory(prefix=".generator-home-", dir=output) as home:
        for directory, correct in (
            (output / TYPESCRIPT_GRAMMAR / "typescript", correct_typescript_grammar),
            (output / TYPESCRIPT_GRAMMAR / "tsx", correct_typescript_grammar),
            (output / PYTHON_GRAMMAR, correct_python_grammar),
        ):
            correct(directory / "src/grammar.json")
            subprocess.run(
                [executable, "generate", "--abi", "14", "src/grammar.json"],
                cwd=directory,
                env={"HOME": home, "LANG": "C", "LC_ALL": "C"},
                stdin=subprocess.DEVNULL,
                check=True,
            )
    executable.unlink()

    (output / "Cargo.lock").write_text(lock)
    (output / ".cargo").mkdir()
    (output / ".cargo/config.toml").write_text(
        '[patch.crates-io]\n'
        + "".join(f'{name} = {{ path = "{path}" }}\n' for name, path in patches.items())
        + f'[env]\nHELOX_SOURCE_GRAMMAR_PROFILE = {{ value = "{PROFILE}", force = true }}\n'
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--crate", type=Path, required=True)
    parser.add_argument("--python-crate", type=Path, required=True)
    parser.add_argument("--generator", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    try:
        prepare(
            args.crate.resolve(),
            args.python_crate.resolve(),
            args.generator.resolve(),
            args.output.resolve(),
        )
    except (ValueError, OSError, subprocess.CalledProcessError) as exc:
        raise SystemExit(str(exc))
