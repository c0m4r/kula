#!/usr/bin/env python3
"""
Check for updates of the Go modules Kula uses and of the pinned Go tools.

Go has no release-age window like npm's min-release-age, so each update is
listed with its release date, and one younger than MIN_RELEASE_AGE_DAYS is
marked to wait: a hijacked release is usually caught within days.

The tools addons/check.sh and CI run (golangci-lint, govulncheck) are pinned in
addons/tools/: NAME.mod has the version of the tool and of every module it is
built from, NAME.sum their hashes. `go tool -modfile=addons/tools/NAME.mod NAME`
builds and runs exactly that, or fails. --pin-tool writes both files anew.
"""

import argparse
import subprocess
import os
import re
import sys
import json
import tempfile
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

MIN_RELEASE_AGE_DAYS = 14

PROJECT_ROOT = Path(__file__).resolve().parent.parent
TOOLS_DIR = PROJECT_ROOT / "addons" / "tools"

# PACKAGE@VERSION with a release named in full: no @latest, no branch.
TOOL_SPEC = re.compile(r"([\w.~/-]+/([\w.-]+))@(v\d+\.\d+\.\d+)")

# What could keep a hash from being checked against the checksum database.
UNPINNING_ENV = {"GOFLAGS", "GOSUMDB", "GONOSUMDB", "GOPRIVATE", "GOINSECURE", "GOWORK"}


def release_age_days(stamp: str) -> float | None:
    """Days since an RFC 3339 module time, or None when it cannot be read."""
    try:
        released = datetime.fromisoformat(stamp.replace("Z", "+00:00"))
    except (AttributeError, ValueError):
        return None
    if released.tzinfo is None:
        return None
    return (datetime.now(timezone.utc) - released).total_seconds() / 86400


def module_objects(stream: str) -> list[dict[str, Any]]:
    """The JSON objects `go list -json` prints one after another."""
    decoder = json.JSONDecoder()
    objects: list[dict[str, Any]] = []
    index = 0
    while True:
        while index < len(stream) and stream[index].isspace():
            index += 1
        if index >= len(stream):
            return objects
        value, index = decoder.raw_decode(stream, index)
        objects.append(value)


def go(*args: str, cwd: Path = PROJECT_ROOT, env: dict[str, str] | None = None) -> str:
    """Runs a go command and returns what it printed."""
    return subprocess.run(
        ["go", *args], cwd=cwd, env=env, capture_output=True, text=True, check=True
    ).stdout


def released(module: dict[str, Any]) -> tuple[str, bool]:
    """When a module version was released, and whether that is long enough ago."""
    age = release_age_days(module.get("Time", ""))
    if age is None:
        return "release date unknown", False
    return (
        f"released {module['Time'][:10]}, {int(age)} days ago",
        age >= MIN_RELEASE_AGE_DAYS,
    )


def report_update(name: str, module: dict[str, Any]) -> bool:
    """Prints the update of a module, and returns whether it is old enough."""
    update = module["Update"]
    when, old_enough = released(update)
    line = f"Update available: {name} ({module.get('Version', '?')} -> {update.get('Version', '?')}, {when})"
    if not old_enough:
        line += f" - wait until it is {MIN_RELEASE_AGE_DAYS} days old"
    print(line)
    return old_enough


def check_go_updates() -> None:
    """Prints the available updates of the modules in go.mod."""
    print("Checking for Go module updates...")

    # Parse go.mod to find which modules are actually used/tracked by this project
    mod_data = json.loads(go("mod", "edit", "-json"))
    tracked_modules = {req["Path"] for req in mod_data.get("Require", [])}

    ready = []
    waiting = 0
    for module in module_objects(go("list", "-m", "-u", "-json", "all")):
        if not module.get("Update") or module.get("Path") not in tracked_modules:
            continue
        if report_update(module["Path"], module):
            ready.append(f"{module['Path']}@{module['Update']['Version']}")
        else:
            waiting += 1

    if not ready and not waiting:
        print("All Go modules are up-to-date!")
    elif not ready:
        print(f"\nNo update is {MIN_RELEASE_AGE_DAYS} days old yet.")
    else:
        print(
            f"\nTo update the modules released at least {MIN_RELEASE_AGE_DAYS} days ago, run:"
        )
        print(f"  go get {' '.join(ready)}")
        print("  go mod tidy")
        print(
            "Check the versions they pull in (git diff go.mod); avoid go get -u, which"
        )
        print("takes the newest release of every dependency, however recent.")


def check_tool_updates() -> None:
    """Prints the available updates of the tools pinned in addons/tools/."""
    print("\nChecking for updates of the pinned tools...")

    ready = []
    waiting = 0
    for pin in sorted(TOOLS_DIR.glob("*.mod")):
        mod_data = json.loads(go("mod", "edit", "-json", str(pin)))
        package = mod_data["Tool"][0]["Path"]
        # The module of a package is the longest path that leads to it.
        path = max(
            (
                req["Path"]
                for req in mod_data["Require"]
                if f"{package}/".startswith(f"{req['Path']}/")
            ),
            key=len,
        )
        module = json.loads(go("list", "-m", "-u", "-json", f"-modfile={pin}", path))
        if not module.get("Update"):
            continue
        if report_update(pin.stem, module):
            ready.append(f"{package}@{module['Update']['Version']}")
        else:
            waiting += 1

    if not ready and not waiting:
        print("All pinned tools are up-to-date!")
    elif ready:
        print("\nTo pin the new version, with its hashes, run:")
        for spec in ready:
            print(f"  ./addons/go_modules_updates.py --pin-tool {spec}")


def pin_tool(spec: str) -> None:
    """Pins a tool, and every module it is built from, by version and hash."""
    match = TOOL_SPEC.fullmatch(spec)
    if not match:
        sys.exit(f"Error: {spec} is not PACKAGE@vX.Y.Z, a package and an exact version")
    package, name, version = match.groups()

    env = {k: v for k, v in os.environ.items() if k not in UNPINNING_ENV}
    env["GOENV"] = "off"
    # The Go version of Kula, which CI builds the tool with, not the local one.
    go_version = json.loads(go("mod", "edit", "-json"))["Go"]

    # From nothing each time: updated in place, the files would keep the hashes
    # of the last version and any newer dependency it had.
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        (work / "go.mod").write_text(
            f"// {name} {version} as addons/check.sh and CI run it. Written by\n"
            f"// ./addons/go_modules_updates.py --pin-tool; do not edit.\n\n"
            f"module kula/tools/{name}\n\ngo {go_version}\n",
            encoding="utf-8",
        )
        go("get", "-tool", spec, cwd=work, env=env)
        go("mod", "tidy", cwd=work, env=env)
        # Builds it from the files as they will be used, before they are.
        go("build", "-o", os.devnull, package, cwd=work, env=env)
        TOOLS_DIR.mkdir(exist_ok=True)
        for made, kept in (("go.mod", f"{name}.mod"), ("go.sum", f"{name}.sum")):
            (TOOLS_DIR / kept).write_bytes((work / made).read_bytes())

    print(f"Pinned {name} {version} in addons/tools/{name}.mod and {name}.sum")


def main() -> None:
    """Reports the available updates, or pins a tool."""
    parser = argparse.ArgumentParser(
        description="Report updates of the Go modules Kula uses and of its pinned tools."
    )
    parser.add_argument(
        "--pin-tool",
        metavar="PACKAGE@VERSION",
        help="pin a tool in addons/tools/ by version and hash, instead of reporting",
    )
    args = parser.parse_args()
    try:
        if args.pin_tool:
            pin_tool(args.pin_tool)
        else:
            check_go_updates()
            check_tool_updates()
    except FileNotFoundError:
        sys.exit("Error: 'go' command is not found.")
    except subprocess.CalledProcessError as e:
        print(f"Error: {e}", file=sys.stderr)
        if e.stderr:
            print(e.stderr, file=sys.stderr)
        sys.exit(1)
    except OSError as e:
        print(f"OS error occurred: {e}", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
