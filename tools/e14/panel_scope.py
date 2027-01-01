"""Select panel CI for the exact GitHub PR merge; uncertainty means full CI."""
import os
import re
import subprocess

# Root tests also consume fleet/contracts and tests/fleet/fairshare. Opt in
# only known independent paths, never the whole fleet/ or tests/fleet/ tree.
ISOLATED = (b"fleet/internal/", b"fleet/cmd/", b"fleet/migrations/",
            b"tests/fleet/descriptor_handoff/")


def git_output(*args):
    return subprocess.check_output(["git", *args])


def select(env, git=git_output):
    run = env.get("GITHUB_RUN_NUMBER", "")
    if (env.get("GITHUB_EVENT_NAME") != "pull_request"
            or env.get("GITHUB_BASE_REF") != "feat-multiple-routes"
            or not re.fullmatch(r"[1-9][0-9]*", run) or run.endswith("0")):
        return "full"
    parents = [env.get(k, "") for k in ("PR_BASE", "PR_HEAD")]
    if not all(re.fullmatch(r"[0-9a-f]{40}", sha) for sha in parents):
        return "full"
    try:
        if git("show", "-s", "--format=%P", "HEAD").strip() != " ".join(parents).encode():
            return "full"
        # Include both sides of renames, even with more than 300 changed files.
        paths = git("diff", "--no-renames", "--name-only", "-z", "HEAD^1", "HEAD", "--")
    except (OSError, subprocess.CalledProcessError):
        return "full"
    if not paths.endswith(b"\0"):
        return "full"
    for path in paths[:-1].split(b"\0"):
        if not path.startswith(ISOLATED) or path.endswith((b"/go.mod", b"/go.sum", b"/go.work", b"/go.work.sum")):
            return "full"
    return "fleet"


if __name__ == "__main__":
    print("mode=" + select(os.environ))
