#!/usr/bin/env bash
# Vendor the upstream rgctl skill into catalog/skills/rgctl at a tag.
#
# Why vendor rather than reference: the skill bundle image is built FROM
# scratch out of catalog/skills, so a shipped skill has to be a file in this
# repository. Upstream is MIT and public (github.com/rgctl/rgctl), so this is
# a copy with recorded provenance, not a fork. To move to a new rgctl release,
# re-run this script with the new tag -- do not hand-edit the vendored files,
# or the next run silently reverts the edit.
#
# One transformation is unavoidable. Upstream carries `rgctl-managed: true` as
# a top-level frontmatter key. The Agent Skills spec closes that set to
# name/description/license/compatibility/metadata/allowed-tools and api/skill
# rejects anything outside it, so the key moves under `metadata`, where the
# spec allows arbitrary entries. The source tag is recorded beside it, so the
# provenance of a vendored file is readable from the file itself.
#
# Keep the rgctl binary in images/agent-base/Containerfile at the same release
# as the skill vendored here: the skill documents commands and flags of a
# specific version, and an agent reading newer instructions against an older
# binary fails in ways that look like the skill is wrong.
#
# Usage: hack/vendor-rgctl-skill.sh v0.4.29

set -euo pipefail

tag="${1:?usage: $0 <rgctl tag, e.g. v0.4.29>}"
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# The four skills upstream publishes. `rgctl` routes any structural question
# to the right command; the other three are the task workflows behind
# /rgctl:migrate, /rgctl:review and /rgctl:vuln. Named explicitly rather than
# globbed, so a skill appearing upstream is a deliberate decision to ship it
# rather than something that arrives in the bundle unnoticed.
SKILLS=(rgctl rgctl-migrate rgctl-review rgctl-vuln)

workdir="$(mktemp -d)"
trap 'rm -rf "${workdir}"' EXIT

echo "Fetching rgctl ${tag}"
curl -sSfL -o "${workdir}/rgctl.tar.gz" \
  "https://github.com/rgctl/rgctl/archive/refs/tags/${tag}.tar.gz"

# The archive's top directory is rgctl-<tag without leading v>; strip it so
# the extract does not depend on that naming. The whole tree is extracted
# rather than a matched subset because selecting one by pattern needs
# --wildcards on GNU tar and rejects it on the bsdtar macOS ships; the extra
# files cost a few seconds in a directory that is deleted on exit.
tar -xzf "${workdir}/rgctl.tar.gz" -C "${workdir}" --strip-components=1

for skill in "${SKILLS[@]}"; do
  src="${workdir}/skills/${skill}"
  dest="${repo_root}/catalog/skills/${skill}"

  if [ ! -f "${src}/SKILL.md" ]; then
    echo "error: ${tag} has no skills/${skill}/SKILL.md" >&2
    exit 1
  fi

  rm -rf "${dest}"
  mkdir -p "$(dirname "${dest}")"
  cp -R "${src}" "${dest}"

  python3 - "${dest}/SKILL.md" "${tag}" "${skill}" <<'PY'
import re
import sys

path, tag, skill = sys.argv[1], sys.argv[2], sys.argv[3]
text = open(path, encoding="utf-8").read()

match = re.match(r"^---\n(.*?)\n---\n", text, re.S)
if not match:
    sys.exit(f"error: {skill}/SKILL.md has no frontmatter")

header = match.group(1)
source = f"https://github.com/rgctl/rgctl/tree/{tag}/skills/{skill}"

# Replace the out-of-spec top-level key with a metadata block carrying the
# same fact plus where this copy came from. If upstream drops the key, append
# the provenance anyway so a vendored file always says it is vendored.
# `license` is a field the spec allows, and recording it is the point of
# vendoring something written elsewhere.
replacement = (
    f"license: MIT\n"
    f'metadata:\n  rgctl-managed: "true"\n  source: {source}\n  tag: {tag}'
)
header, count = re.subn(
    r"^rgctl-managed:\s*true\s*$", replacement, header, flags=re.M
)
if count == 0:
    header = header.rstrip("\n") + "\n" + replacement

open(path, "w", encoding="utf-8").write("---\n" + header + "\n---\n" + text[match.end():])
PY

  echo "  vendored ${skill} -> ${dest#"${repo_root}"/}"
done

echo "Vendored ${#SKILLS[@]} rgctl skill(s) at ${tag}"
