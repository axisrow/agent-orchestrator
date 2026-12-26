"""Single cold local Git and smoke-agent sample. Run via benchmark.sh."""
import json
import resource
import subprocess
from contextlib import contextmanager
from pathlib import Path
from time import monotonic_ns

root = Path.cwd()
home = Path.home()
task = "fixture-584"
stages = []


def run(*args, cwd=root, payload=""):
    return subprocess.run(args, cwd=cwd, input=payload, text=True, check=True,
                          stdout=subprocess.PIPE).stdout.strip()


@contextmanager
def stage(name):
    start = monotonic_ns()
    yield
    stages.append(dict(stage=name, start_ns=start - origin, end_ns=monotonic_ns() - origin))


def sample():
    with stage("fixture"):
        run("bash", "test/onboarding/create-fixtures.sh")
        repo, = (home / "dev/ao-onboarding-demo/fixtures").glob("run.*")
        clone = repo / "reuse/sample"
        remote = repo / "sample.git"
        tree = repo / "worker"
        base = run("git", "rev-parse", "main", cwd=remote)
    with stage("worktree"):
        run("git", "worktree", "add", "-q", "-b", task, tree, "main", cwd=clone)
    with stage("agent_echo"):
        output = run("sh", root / "cloud/test/fake-claude.sh", cwd=tree, payload=task + "\n")
        receipt = f"received: {task}"
        if output.splitlines()[1:] != [receipt]:
            raise ValueError("Missing or duplicate smoke agent receipt")
    with stage("commit"):
        (tree / "receipt.txt").write_text(receipt + "\n")
        run("git", "add", "receipt.txt", cwd=tree)
        run("git", "commit", "-qm", task, cwd=tree)
        head = run("git", "rev-parse", "HEAD", cwd=tree)
    with stage("push"):
        run("git", "push", "-q", "origin", f"HEAD:refs/heads/{task}", cwd=tree)
    with stage("verify"):
        if (run("git", "rev-list", f"main..{task}", cwd=remote) != head
                or run("git", "rev-parse", "main", cwd=remote) != base
                or run("git", "show", f"{task}:receipt.txt", cwd=remote) != receipt):
            raise ValueError("Expected one matching commit and receipt, unchanged main")
    with stage("remove_worktree"):
        run("git", "worktree", "remove", tree, cwd=clone)
    return head


if __name__ == "__main__":
    if not (home / "sockets").is_file() or not home.name.startswith("ao-benchmark."):
        raise SystemExit("Run bash test/headless/benchmark.sh")
    revision = run("git", "rev-parse", "HEAD")
    git = run("git", "--version")
    before = resource.getrusage(resource.RUSAGE_CHILDREN)
    origin = monotonic_ns()
    commit = sample()
    wall = monotonic_ns() - origin
    usage = resource.getrusage(resource.RUSAGE_CHILDREN)
    print(json.dumps({
        "scenario": "git-smoke-cold",
        "task": task,
        "revision": revision,
        "git": git,
        "fixture_commit": commit,
        "wall_ns": wall,
        "stages": stages,
        "child_cpu_s": (usage.ru_utime - before.ru_utime
                        + usage.ru_stime - before.ru_stime),
        "child_max_rss_kib": usage.ru_maxrss,
    }))
