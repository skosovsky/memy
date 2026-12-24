"""Build a private Go proxy in dependency order from the isolated checkout."""
import io
import json
import re
from pathlib import Path
import subprocess
import sys
import zipfile

version, directory, action = sys.argv[1:]
work = Path(directory)
root = Path.cwd()
proxy = work / "proxy"
modules = {}
internal = set((work / "module-paths").read_text().splitlines())


def retire_internal_sums(folder, manifest):
    # Drop only rows belonging to the exact internal requirements being replaced.
    previous = {(r["Path"], r["Version"]) for r in manifest.get("Require") or []
                if r["Path"] in internal and r["Version"] != version}
    sums = folder / "go.sum"
    if not previous or not sums.exists():
        return
    kept = []
    for row in sums.read_text().splitlines(keepends=True):
        fields = row.split()
        if (len(fields) == 3 and (fields[0], fields[1].removesuffix("/go.mod")) in previous
                and re.fullmatch(r"h1:[A-Za-z0-9+/]{43}=", fields[2])):
            continue
        kept.append(row)
    sums.write_text("".join(kept))


def check_module_files(folder, files):
    # Match the portable paths and limits required by x/mod/zip before
    # creating a proxy, including paths of files inherited by submodules.
    seen = {}
    total = 0
    for path in files:
        name = path.relative_to(folder) if path.is_relative_to(folder) else Path("LICENSE")
        for part in name.parts:
            if (part.endswith(".") or re.fullmatch(r"CON|PRN|AUX|NUL|(?:COM|LPT)[1-9]",
                                                  part.partition(".")[0], re.IGNORECASE)
                    or not all(c.isalpha() or c in "0123456789!#$%&()+,-.=@[]^_{}~ " for c in part)):
                sys.exit(f"invalid module file path: {path.relative_to(root)}")
        for item in [name, *name.parents]:
            key = str(item).casefold()
            record = (item, item == name)
            if seen.setdefault(key, record) != record:
                sys.exit(f"module path collision: {path.relative_to(root)}")
        size = path.stat().st_size
        if str(name) in {"go.mod", "LICENSE"} and size > 16 << 20:
            sys.exit(f"oversized module input: {path.relative_to(root)}")
        total += size
    if total > 500 << 20:
        sys.exit(f"module too large: {folder}")


git = ["git", "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "-c", "push.gpgSign=false"]
folders = [root / line for line in (work / "modules").read_text().splitlines()]
members = {folder: [] for folder in folders}
entries = subprocess.check_output(git + ["ls-files", "--stage", "-z"]).decode().split("\0")[:-1]
for entry in entries:
    metadata, filename = entry.split("\t", 1)
    mode, oid, stage = metadata.split()
    path = root / filename
    folder = next(parent for parent in path.parents if parent in members)
    relative = path.relative_to(folder)
    # A checkout with core.symlinks=false materializes index symlinks as text.
    if (mode not in {"100644", "100755"} or stage != "0"
            or path.is_symlink() or not path.is_file()
            or {"vendor", ".bzr", ".git", ".hg", ".svn"}.intersection(Path(filename).parts[:-1])
            or relative.as_posix() == ".hg_archival.txt"
            or (path.name.casefold() == "go.mod" and relative.as_posix() != "go.mod")):
        sys.exit(f"unsupported candidate input: {filename}")
    # Go reads .mod responses and inherited licenses from raw Git blobs.
    if str(relative) == "go.mod" or filename == "LICENSE":
        if subprocess.check_output(git + ["cat-file", "blob", oid]) != path.read_bytes():
            sys.exit(f"Git blob bytes differ: {filename}")
    members[folder].append(path)

for folder, files in members.items():
    for name in ("go.mod", "go.sum", "LICENSE"):
        path = folder / name
        if (path.exists() or path.is_symlink()) and path not in files:
            sys.exit(f"unindexed module input: {path.relative_to(root)}")
    inherited = [root / "LICENSE"] if (root / "LICENSE").is_file() and not (folder / "LICENSE").exists() else []
    check_module_files(folder, files + inherited)

# Compare the unedited index with Git's Go module export before preparing sums.
# A tree has no commit metadata, so disallow commit-dependent substitutions.
paths = [str(path.relative_to(root)) for group in members.values() for path in group]
attrs = subprocess.check_output(git + ["check-attr", "--cached", "-z", "--stdin", "export-subst"],
                                input=b"".join(name.encode() + b"\0" for name in paths)).split(b"\0")
for name, value in zip(attrs[::3], attrs[2::3]):
    if value == b"set":
        sys.exit(f"unsupported export-subst: {name.decode()}")
tree = subprocess.check_output(git + ["write-tree"]).decode().strip()
export = subprocess.check_output(git + ["-c", "core.autocrlf=input", "-c", "core.eol=lf",
                                        "archive", "--format=zip", "--prefix=prefix/", tree])
with zipfile.ZipFile(io.BytesIO(export)) as snapshot:
    for filename in paths:
        try:
            expected = snapshot.read("prefix/" + filename)
        except KeyError:
            sys.exit(f"missing Git archive input: {filename}")
        if expected != (root / filename).read_bytes():
            sys.exit(f"Git archive bytes differ: {filename}")
del export

if action == "check":
    sys.exit(0)

for folder in folders:
    for filename in ("go.mod", "go.sum"):
        file = folder / filename
        if file.is_symlink() or (file.exists() and not file.is_file()):
            sys.exit(f"invalid manifest file: {file}")
    manifest = json.loads(subprocess.check_output(["go", "mod", "edit", "-json"], cwd=folder))
    if action == "prepare":
        edits = ["-require=" + r["Path"] + "@" + version
                 for r in manifest.get("Require") or [] if r["Path"] in internal]
        for replace in manifest.get("Replace") or []:
            old = replace["Old"]
            if old["Path"] in internal:
                suffix = "@" + old["Version"] if old.get("Version") else ""
                edits.append("-dropreplace=" + old["Path"] + suffix)
        if edits:
            retire_internal_sums(folder, manifest)
            subprocess.run(["go", "mod", "edit", *edits], cwd=folder, check=True)
            manifest = json.loads(subprocess.check_output(["go", "mod", "edit", "-json"], cwd=folder))
    if manifest.get("Replace"):
        sys.exit(f"unexpected replacement in {folder}")
    modules[manifest["Module"]["Path"]] = (folder, manifest)

if set(modules) != internal:
    sys.exit("candidate module paths changed")



def go(folder, *args):
    subprocess.run(["go", *args], cwd=folder, check=True, stdin=subprocess.DEVNULL)


done = set()
pending = set()


def publish(name):
    if name in done:
        return
    if name in pending:
        sys.exit("cyclic internal module graph")
    pending.add(name)
    folder, manifest = modules[name]
    for dep in manifest.get("Require") or []:
        if dep["Path"] in modules:
            if dep["Version"] != version:
                sys.exit("incorrect internal version")
            publish(dep["Path"])
            if action == "prepare":
                go(folder, "mod", "download", dep["Path"])
    if action == "prepare":
        go(folder, "mod", "tidy", "-diff")
        go(folder, "mod", "verify")
    if action == "prepare" and (folder / "go.sum").exists() and folder / "go.sum" not in members[folder]:
        members[folder].append(folder / "go.sum")
    escaped = "".join("!" + c.lower() if c.isupper() else c for c in name)
    target = proxy / escaped / "@v"
    target.mkdir(parents=True, exist_ok=True)
    (target / "list").write_text(version + "\n")
    (target / (version + ".info")).write_text(json.dumps(
        {"Version": version, "Time": "2026-01-01T00:00:00Z"}))
    (target / (version + ".mod")).write_bytes((folder / "go.mod").read_bytes())
    prefix = name + "@" + version + "/"
    with zipfile.ZipFile(target / (version + ".zip"), "w") as archive:
        for path in members[folder]:
            archive.write(path, prefix + str(path.relative_to(folder)))
        if (root / "LICENSE").is_file() and not (folder / "LICENSE").exists():
            archive.write(root / "LICENSE", prefix + "LICENSE")
    done.add(name)


for name in modules:
    publish(name)

if action == "verify":
    for folder, _ in modules.values():
        go(folder, "list", "-mod=readonly", "-deps", "-test", "./...")
        go(folder, "mod", "verify")
    consumer = work / "consumer"
    consumer.mkdir(exist_ok=True)
    (consumer / "go.mod").write_text("module example.invalid/check\n")
    for name in modules:
        go(consumer, "mod", "edit", "-require=" + name + "@" + version)
    (consumer / "check.go").write_text('package check\nimport _ "' + next(iter(modules)) + '"\n')
    go(consumer, "build", "-mod=mod", "./...")
    for name in modules:
        go(consumer, "test", "-mod=mod", "-run=^$", name + "/...")
    go(consumer, "mod", "verify")
