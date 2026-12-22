"""Validate the checkout before passing any version strings to downstream jobs."""

from datetime import datetime, timezone
import os
import re
import subprocess


def resolve(ref):
    return subprocess.check_output(
        ["git", "rev-parse", "--verify", "--end-of-options", ref], text=True
    ).strip()


def metadata(env, rev=resolve):
    event, ref = env["GITHUB_EVENT_NAME"], env["GITHUB_REF"]
    if event not in ("workflow_dispatch", "push"):
        raise ValueError("unexpected release event")
    publish = event == "push"
    commit = rev("HEAD^{commit}")
    if rev(env["GITHUB_SHA"] + "^{commit}") != commit:
        raise ValueError("checkout does not match event commit")
    tag = env.get("INPUT_TAG", "")
    if ref.startswith("refs/tags/"):
        if tag and ref != "refs/tags/" + tag:
            raise ValueError("input tag does not match selected ref")
        tag = ref.removeprefix("refs/tags/")
    elif event == "push":
        raise ValueError("only tag pushes can publish")

    tag_object = ""
    if tag:
        # SemVer subset portable to Docker tags. No build suffix, multiline
        # strings, leading zeroes on numeric components, or implicit trimming.
        number = r"(?:0|[1-9][0-9]*)"
        if len(tag) > 129 or not re.fullmatch(
            rf"v{number}\.{number}\.{number}(?:-[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*)?", tag
        ):
            raise ValueError("expected vMAJOR.MINOR.PATCH with optional prerelease")
        for part in tag.partition("-")[2].split("."):
            if part.isdigit() and not re.fullmatch(number, part):
                raise ValueError("invalid prerelease number")
        # Resolve the exact tag, not an ambiguous branch or a revision expression.
        tag_object = rev("refs/tags/" + tag)
        if rev(tag_object + "^{commit}") != commit:
            raise ValueError("tag does not point to the checked-out commit")
    elif publish or not ref.startswith("refs/heads/"):
        raise ValueError("publishing requires an existing version tag")
    else:
        tag = "v0.0.0-dev." + commit[:12]

    version = tag[1:]
    prerelease = "-" in version
    image = "ghcr.io/" + env["GITHUB_REPOSITORY"].lower()
    aliases = [version, "sha-" + commit[:12]]
    if not prerelease:
        aliases += [version.rsplit(".", 1)[0], version.split(".", 1)[0], "latest"]
    return {
        "tag": tag,
        "tag_object": tag_object,
        "version": version,
        "commit": commit,
        "build_time": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "is_prerelease": str(prerelease).lower(),
        "should_publish": str(publish).lower(),
        "image": image,
        "image_tags": ",".join(f"{image}:{alias}" for alias in aliases),
        "agent_image": image + "-agent",
        "agent_image_tags": ",".join(f"{image}-agent:{alias}" for alias in aliases),
    }


if __name__ == "__main__":
    for key, value in metadata(os.environ).items():
        print(f"{key}={value}")
