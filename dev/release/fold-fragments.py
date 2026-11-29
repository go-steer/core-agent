#!/usr/bin/env python3
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Validate, render, and fold per-PR changelog fragments under changelog.d/.

Shared by:
  - dev/tools/verify-release-notes  (validate)
  - dev/release/cut-dev-tag.sh      (fold-dev)
  - dev/release/cut-ga-tag.sh       (fold-ga)
  - dev/release/compose-release-notes.sh (render)
"""

from __future__ import annotations

import argparse
from collections import OrderedDict
from dataclasses import dataclass
import os
from pathlib import Path
import re
import sys
import tempfile

UNRELEASED_POINTER = (
    "_Unreleased entries live in [`changelog.d/`](changelog.d/) "
    "and are folded here at release time._"
)

# Contract with examples/internal/recipecheck/minversion.go (FoldTrailerPrefix).
FOLD_TRAILER_PREFIX = "_Pre-release history: cut incrementally as "

FILENAME_RE = re.compile(
    r"^([1-9][0-9]*)(?:-([a-z0-9][a-z0-9-]*))?\.(feat|bug|docs|cleanup|security|breaking)\.md$"
)

# Matches trailing `([#NNN](https://github.com/...))` with optional comma-separated links.
TRAILING_LINKS_RE = re.compile(
    r"\((\[#[0-9]+\]\(https://github\.com/[^)]+\)"
    r"(?:,\s*\[#[0-9]+\]\(https://github\.com/[^)]+\))*)\)\s*$"
)
SINGLE_LINK_RE = re.compile(r"\[#([0-9]+)\]\((https://github\.com/[^)]+)\)")
# Matches verify-apidiff's `^[[:space:]]*-[[:space:]]+\*\*BREAKING:\*\*` pattern
# so extra whitespace after `-` can never satisfy apidiff while slipping past
# fold-ga's breaking-change hoisting and non-major GA gate.
BREAKING_BULLET_RE = re.compile(r"^-\s+\*\*BREAKING:\*\*")

SUFFIX_TO_KIND = {
    "feat": "Feature",
    "bug": "Bug or Regression",
    "docs": "Documentation",
    "cleanup": "Other (Cleanup)",
    "security": "Security",
    "breaking": "Changed",
}

KIND_ORDER = [
    "Feature",
    "Bug or Regression",
    "Documentation",
    "Other (Cleanup)",
    "Security",
    "Changed",
]


@dataclass(frozen=True)
class Fragment:
    issue: int
    slug: str
    suffix: str
    kind: str
    line: str
    path: Path


def load_fragments(
    changelog_dir: Path,
    *,
    max_chars: int = 300,
    require_dir: bool = True,
) -> tuple[list[Fragment], list[str]]:
    """Load and validate all fragments under changelog_dir."""
    errors: list[str] = []
    if not changelog_dir.exists():
        if require_dir:
            errors.append(f"{changelog_dir}: directory does not exist")
        return [], errors
    if not changelog_dir.is_dir():
        errors.append(f"{changelog_dir}: not a directory")
        return [], errors

    fragments: list[Fragment] = []
    for entry in sorted(changelog_dir.iterdir(), key=lambda p: p.name):
        if entry.name == "README.md":
            if entry.is_symlink() or not entry.is_file():
                errors.append(f"{entry}: README.md must be a regular file")
            continue
        if entry.is_symlink() or not entry.is_file():
            errors.append(f"{entry}: unexpected directory or non-regular file in {changelog_dir}")
            continue

        m = FILENAME_RE.match(entry.name)
        if not m:
            errors.append(
                f"{entry}: invalid fragment filename "
                "(expected <issue>[-<slug>].<feat|bug|docs|cleanup|security|breaking>.md)"
            )
            continue

        issue_str, slug, suffix = m.group(1), m.group(2) or "", m.group(3)
        issue = int(issue_str)

        try:
            text = entry.read_text(encoding="utf-8")
        except UnicodeDecodeError as exc:
            errors.append(f"{entry}: not valid UTF-8 ({exc})")
            continue

        non_empty = [line for line in text.splitlines() if line.strip() != ""]
        if len(non_empty) == 0:
            errors.append(f"{entry}: fragment is empty")
            continue
        if len(non_empty) > 1:
            errors.append(
                f"{entry}: fragment must contain exactly one non-empty line "
                f"(found {len(non_empty)})"
            )
            continue

        raw = non_empty[0]
        if not raw.startswith("- "):
            errors.append(
                f"{entry}: fragment line must start with '- ' "
                f"(no leading whitespace, headings, or prose): {raw[:80]}"
            )
            continue
        if len(raw) > 2 and raw[2].isspace():
            errors.append(
                f"{entry}: fragment line must have exactly one space after '-': {raw[:80]}"
            )
            continue

        if len(raw) > max_chars:
            errors.append(
                f"{entry}: bullet is {len(raw)} chars (max {max_chars}): {raw[:80]}..."
            )

        lm = TRAILING_LINKS_RE.search(raw)
        if not lm:
            errors.append(
                f"{entry}: bullet must end with a ([#NNN](https://github.com/...)) link: "
                f"{raw[:80]}..."
            )
        else:
            links = SINGLE_LINK_RE.findall(lm.group(1))
            if not any(
                num == issue_str
                and re.search(rf"/(?:issues|pull)/{re.escape(issue_str)}$", url)
                for num, url in links
            ):
                errors.append(
                    f"{entry}: trailing issue link(s) must include #{issue_str} "
                    f"matching filename '{entry.name}'"
                )

        if suffix == "breaking":
            if not raw.startswith("- **BREAKING:** "):
                errors.append(
                    f"{entry}: .breaking.md fragment must start with '- **BREAKING:** '"
                )
        elif BREAKING_BULLET_RE.match(raw):
            errors.append(
                f"{entry}: breaking bullet must use the '.breaking.md' filename suffix"
            )

        fragments.append(
            Fragment(
                issue=issue,
                slug=slug,
                suffix=suffix,
                kind=SUFFIX_TO_KIND[suffix],
                line=raw.rstrip(),
                path=entry,
            )
        )

    # Deterministic order per D5: descending numeric <issue>, then ascending <slug>.
    fragments.sort(key=lambda f: (-f.issue, f.slug, f.suffix))
    return fragments, errors


def split_changelog(src: str) -> tuple[str, list[str]]:
    """Split CHANGELOG.md into (preamble, [section, ...]) at `## [` headers."""
    parts = re.split(r"(?m)(?=^## \[)", src)
    return parts[0], parts[1:]


def parse_header(section: str) -> tuple[str | None, bool, bool]:
    """Return (label, is_ga, is_unreleased)."""
    m = re.match(r"## \[([^\]]+)\](?: — (\d{4}-\d{2}-\d{2}))?", section)
    if not m:
        return None, False, False
    label = m.group(1)
    if label == "Unreleased":
        return label, False, True
    is_ga = bool(re.fullmatch(r"\d+\.\d+\.\d+", label))
    return label, is_ga, False


def validate_unreleased_section(
    changelog_path: Path,
    *,
    strict_pointer: bool = True,
) -> list[str]:
    """Check that `## [Unreleased]` is the first and only such section and has no bullets/subsections."""
    errors: list[str] = []
    if not changelog_path.is_file():
        return [f"{changelog_path}: file not found"]

    text = changelog_path.read_text(encoding="utf-8")
    _, sections = split_changelog(text)
    if not sections:
        return [f"{changelog_path}: missing '## [Unreleased]' section"]

    first_label, _, first_is_unreleased = parse_header(sections[0])
    if not first_is_unreleased:
        return [
            f"{changelog_path}: expected '## [Unreleased]' as first section; "
            f"found '## [{first_label}]'"
        ]

    for sec in sections[1:]:
        _, _, is_unrel = parse_header(sec)
        if is_unrel:
            errors.append(f"{changelog_path}: duplicate '## [Unreleased]' section")

    m = re.match(r"^## \[Unreleased\][ \t]*\r?\n?", sections[0])
    if not m:
        return [f"{changelog_path}: malformed '## [Unreleased]' heading"]

    unreleased = sections[0][m.end() :]
    pointer_count = 0
    for lineno, raw in enumerate(unreleased.splitlines(), start=1):
        stripped = raw.strip()
        if not stripped:
            continue
        if stripped == UNRELEASED_POINTER and raw == stripped:
            pointer_count += 1
            if pointer_count > 1:
                errors.append(
                    f"{changelog_path}: duplicate changelog.d/ pointer under ## [Unreleased]"
                )
            continue
        if not strict_pointer and stripped.startswith("_No unreleased changes"):
            continue
        if raw.lstrip().startswith("- "):
            errors.append(
                f"{changelog_path}: [Unreleased] line {lineno}: bullet directly in "
                "CHANGELOG.md is forbidden; add a fragment in changelog.d/ instead: "
                f"{raw[:80]}"
            )
            continue
        if raw.startswith("### ") or raw.startswith("#### "):
            errors.append(
                f"{changelog_path}: [Unreleased] line {lineno}: subsection "
                f"'{stripped}' directly in CHANGELOG.md is forbidden; add a fragment "
                "in changelog.d/ instead"
            )
            continue
        errors.append(
            f"{changelog_path}: [Unreleased] line {lineno}: unexpected line under "
            f"## [Unreleased] (expected only the static changelog.d/ pointer): {raw[:80]}"
        )

    if strict_pointer and pointer_count == 0:
        errors.append(
            f"{changelog_path}: ## [Unreleased] must contain the static pointer: "
            f"{UNRELEASED_POINTER}"
        )

    return errors


def atomic_write_text(path: Path, content: str) -> None:
    """Write content via a sibling temp file and atomic rename, preserving file mode."""
    mode = (path.stat().st_mode & 0o777) if path.exists() else 0o644
    fd, tmp_name = tempfile.mkstemp(
        prefix=f".{path.name}.",
        suffix=".tmp",
        dir=str(path.parent),
    )
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(content)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(tmp_name, mode)
        os.replace(tmp_name, path)
    except BaseException:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def render_changes_by_kind(fragments: list[Fragment]) -> str:
    """Render fragments as a `### Changes by Kind` markdown block."""
    if not fragments:
        return ""
    buckets: OrderedDict[str, list[str]] = OrderedDict((k, []) for k in KIND_ORDER)
    for frag in fragments:
        buckets[frag.kind].append(frag.line)

    lines = ["### Changes by Kind", ""]
    for kind in KIND_ORDER:
        bullets = buckets[kind]
        if not bullets:
            continue
        lines.append(f"#### {kind}")
        lines.extend(bullets)
        lines.append("")
    return "\n".join(lines).rstrip() + "\n"


def strip_breaking_prefix(bullet: str) -> str:
    """Strip `- **BREAKING:** ` (with any spacing after `-`) when hoisting to Breaking Changes."""
    return re.sub(r"^-\s+\*\*BREAKING:\*\*\s*", "- ", bullet)


def render_breaking_only(fragments: list[Fragment]) -> str:
    """Render `.breaking.md` fragments as a `### Breaking Changes` markdown block."""
    breaking = [strip_breaking_prefix(f.line) for f in fragments if f.suffix == "breaking"]
    if not breaking:
        return ""
    lines = ["### Breaking Changes", "", *breaking]
    return "\n".join(lines) + "\n"


def cmd_validate(args: argparse.Namespace) -> int:
    errors: list[str] = []
    if args.changelog:
        errors.extend(validate_unreleased_section(Path(args.changelog), strict_pointer=True))
    _, frag_errors = load_fragments(
        Path(args.changelog_dir),
        max_chars=args.max_chars,
        require_dir=True,
    )
    errors.extend(frag_errors)
    if errors:
        for err in errors:
            print(f"  {err}", file=sys.stderr)
        return 1
    return 0


def cmd_render(args: argparse.Namespace) -> int:
    fragments, errors = load_fragments(
        Path(args.changelog_dir),
        max_chars=args.max_chars,
        require_dir=False,
    )
    if errors:
        for err in errors:
            print(f"error: {err}", file=sys.stderr)
        return 1
    out = render_breaking_only(fragments) if args.breaking_only else render_changes_by_kind(fragments)
    if out:
        sys.stdout.write(out)
    return 0


def cmd_fold_dev(args: argparse.Namespace) -> int:
    tag = args.tag
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+-[A-Za-z0-9.]+", tag):
        print(f"error: expected pre-release tag vX.Y.Z-<pre>; got: {tag}", file=sys.stderr)
        return 1
    version = tag.removeprefix("v")
    cl_path = Path(args.changelog)
    frag_dir = Path(args.changelog_dir)

    unrel_errors = validate_unreleased_section(cl_path, strict_pointer=False)
    if unrel_errors:
        for err in unrel_errors:
            print(f"error: {err}", file=sys.stderr)
        return 1

    fragments, frag_errors = load_fragments(
        frag_dir,
        max_chars=args.max_chars,
        require_dir=True,
    )
    if frag_errors:
        for err in frag_errors:
            print(f"error: {err}", file=sys.stderr)
        return 1
    if not fragments:
        print(
            f"error: no changelog fragments found in {frag_dir}/.\n"
            "Add changelog.d/<issue>[-<slug>].<kind>.md fragments first, then re-run.",
            file=sys.stderr,
        )
        return 1

    src = cl_path.read_text(encoding="utf-8")
    preamble, sections = split_changelog(src)
    if not sections:
        print(f"error: {cl_path} has no `## [` sections", file=sys.stderr)
        return 1
    first_label, _, first_is_unreleased = parse_header(sections[0])
    if not first_is_unreleased:
        print(
            f"error: expected `## [Unreleased]` as first section; found `## [{first_label}]`",
            file=sys.stderr,
        )
        return 1
    for sec in sections:
        label, _, _ = parse_header(sec)
        if label == version:
            print(f"error: `## [{version}]` already exists in {cl_path}", file=sys.stderr)
            return 1

    rendered = render_changes_by_kind(fragments)
    tail = sections[1:]
    sep = "\n" if tail else ""
    new_block = (
        f"## [Unreleased]\n\n"
        f"{UNRELEASED_POINTER}\n\n"
        f"## [{version}] — {args.date}\n\n"
        f"{rendered}{sep}"
    )
    out = preamble + new_block + "".join(tail)
    atomic_write_text(cl_path, out)

    for frag in fragments:
        frag.path.unlink()
    return 0


def cmd_fold_ga(args: argparse.Namespace) -> int:
    tag = args.tag
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag):
        print(f"error: expected stable tag vX.Y.Z; got: {tag}", file=sys.stderr)
        return 1
    version = tag.removeprefix("v")
    cl_path = Path(args.changelog)
    frag_dir = Path(args.changelog_dir)

    unrel_errors = validate_unreleased_section(cl_path, strict_pointer=False)
    if unrel_errors:
        for err in unrel_errors:
            print(f"error: {err}", file=sys.stderr)
        return 1

    fragments, frag_errors = load_fragments(
        frag_dir,
        max_chars=args.max_chars,
        require_dir=False,
    )
    if frag_errors:
        for err in frag_errors:
            print(f"error: {err}", file=sys.stderr)
        return 1

    src = cl_path.read_text(encoding="utf-8")
    preamble, sections = split_changelog(src)
    if not sections:
        print(f"error: {cl_path} has no `## [` sections", file=sys.stderr)
        return 1
    first_label, _, first_is_unreleased = parse_header(sections[0])
    if not first_is_unreleased:
        print(
            f"error: expected `## [Unreleased]` as first section; found `## [{first_label}]`",
            file=sys.stderr,
        )
        return 1
    for sec in sections:
        label, is_ga, _ = parse_header(sec)
        if is_ga and label == version:
            print(f"error: `## [{version}]` already exists in {cl_path}", file=sys.stderr)
            return 1

    fold_end = len(sections)
    for i, sec in enumerate(sections[1:], start=1):
        _, is_ga, _ = parse_header(sec)
        if is_ga:
            fold_end = i
            break

    prerelease_sections = sections[1:fold_end]
    tail = sections[fold_end:]

    buckets: OrderedDict[str, list[str]] = OrderedDict((k, []) for k in KIND_ORDER)
    extra_kinds: OrderedDict[str, list[str]] = OrderedDict()
    frag_breaking: list[str] = []
    explicit_breaking: list[str] = []
    prerelease_breaking: list[str] = []
    folded_meta: list[tuple[str, str | None]] = []

    # Fragments are newest (post-last-prerelease) and already sorted by (-issue, slug).
    for frag in fragments:
        if frag.suffix == "breaking" or BREAKING_BULLET_RE.match(frag.line):
            frag_breaking.append(strip_breaking_prefix(frag.line))
        else:
            buckets[frag.kind].append(frag.line)

    # Fold pre-release sections newest-first, preserving source order within each.
    breaking_block_re = re.compile(r"(?ms)^### Breaking Changes\s*\n(.*?)(?=^### |\Z)")
    for section in prerelease_sections:
        label, _, _ = parse_header(section)
        m_date = re.match(r"## \[[^\]]+\] — (\d{4}-\d{2}-\d{2})", section)
        if label:
            folded_meta.append((label, m_date.group(1) if m_date else None))

        for m_brk in breaking_block_re.finditer(section):
            for bul in re.findall(r"(?m)^- .+(?:\n  .+)*", m_brk.group(1)):
                explicit_breaking.append(bul.rstrip())

        # Strip `### Breaking Changes` spans before scanning `#### <Kind>` so a
        # subheading inside Breaking Changes is not duplicated into Changes by Kind.
        section_no_breaking = breaking_block_re.sub("", section)
        for m_kind in re.finditer(
            r"(?ms)^#### ([^\n]+?)\s*\n(.*?)(?=^#### |^### |^## |\Z)",
            section_no_breaking,
        ):
            kind = m_kind.group(1).strip()
            body = m_kind.group(2)
            for bul in re.findall(r"(?m)^- .+(?:\n  .+)*", body):
                bul = bul.rstrip()
                if BREAKING_BULLET_RE.match(bul):
                    prerelease_breaking.append(strip_breaking_prefix(bul))
                    continue
                if kind in buckets:
                    buckets[kind].append(bul)
                else:
                    extra_kinds.setdefault(kind, []).append(bul)

    all_breaking = frag_breaking + explicit_breaking + prerelease_breaking
    if all_breaking and not re.fullmatch(r"\d+\.0\.0", version):
        print(
            f"error: cannot cut non-major GA release {tag} with breaking changes "
            f"({len(all_breaking)} breaking bullet(s) found); a major version bump is required "
            "(see docs/compatibility-policy.md).",
            file=sys.stderr,
        )
        return 1

    any_bullets = any(buckets[k] for k in KIND_ORDER) or any(extra_kinds.values())
    if not any_bullets and not all_breaking:
        print(
            f"error: found nothing to fold — no fragments in {frag_dir}/ "
            "and no pre-release sections between [Unreleased] and the previous GA.",
            file=sys.stderr,
        )
        return 1

    lines = [
        "## [Unreleased]",
        "",
        UNRELEASED_POINTER,
        "",
        f"## [{version}] — {args.date}",
        "",
        "<HEADLINE — replace this paragraph before committing. "
        "Write a 3-5 sentence operator-facing summary of what changed "
        f"between the previous GA and {version}: theme, top features, "
        "notable breaking changes, migration story.>",
        "",
    ]

    if all_breaking:
        lines.append("### Breaking Changes")
        lines.append("")
        lines.extend(all_breaking)
        lines.append("")

    if any_bullets:
        lines.append("### Changes by Kind")
        lines.append("")
        for kind in KIND_ORDER:
            bullets = buckets[kind]
            if not bullets:
                continue
            lines.append(f"#### {kind}")
            lines.extend(bullets)
            lines.append("")
        for kind, bullets in extra_kinds.items():
            lines.append(f"#### {kind}")
            lines.extend(bullets)
            lines.append("")

    if folded_meta:
        parts_hist = [
            f"`v{label}` ({date})" if date else f"`v{label}`"
            for label, date in folded_meta
        ]
        lines.append(
            FOLD_TRAILER_PREFIX
            + ", ".join(parts_hist)
            + ". The GitHub Release pages for each pre-release tag retain "
            "their historical release notes; this CHANGELOG folds them "
            "into the GA entry per Keep a Changelog convention._"
        )
        lines.append("")

    sep = "\n" if tail else ""
    new_block = "\n".join(lines) + sep
    out = preamble + new_block + "".join(tail)
    atomic_write_text(cl_path, out)

    for frag in fragments:
        frag.path.unlink()
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    p_val = sub.add_parser("validate", help="Validate changelog.d/ and static [Unreleased]")
    p_val.add_argument("--changelog-dir", default="changelog.d")
    p_val.add_argument("--changelog", default=None)
    p_val.add_argument("--max-chars", type=int, default=300)
    p_val.set_defaults(func=cmd_validate)

    p_ren = sub.add_parser("render", help="Render changelog.d/ fragments to stdout")
    p_ren.add_argument("--changelog-dir", default="changelog.d")
    p_ren.add_argument("--breaking-only", action="store_true")
    p_ren.add_argument("--max-chars", type=int, default=300)
    p_ren.set_defaults(func=cmd_render)

    p_dev = sub.add_parser("fold-dev", help="Fold changelog.d/ into a pre-release section")
    p_dev.add_argument("--changelog", default="CHANGELOG.md")
    p_dev.add_argument("--changelog-dir", default="changelog.d")
    p_dev.add_argument("--tag", required=True)
    p_dev.add_argument("--date", required=True)
    p_dev.add_argument("--max-chars", type=int, default=300)
    p_dev.set_defaults(func=cmd_fold_dev)

    p_ga = sub.add_parser("fold-ga", help="Fold pre-release sections + changelog.d/ into GA")
    p_ga.add_argument("--changelog", default="CHANGELOG.md")
    p_ga.add_argument("--changelog-dir", default="changelog.d")
    p_ga.add_argument("--tag", required=True)
    p_ga.add_argument("--date", required=True)
    p_ga.add_argument("--max-chars", type=int, default=300)
    p_ga.set_defaults(func=cmd_fold_ga)

    return parser


def main() -> int:
    parser = build_parser()
    args = parser.parse_args()
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
