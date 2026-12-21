# Overview · 100 sessions, one new project

An 80-second English demo of Agent Orchestrator. The initial 90 sessions
include working, idle, blocked, unknown and exited workers. Only 26 are
working in the opening frame. Other projects change state while the new
project runs. The total reaches 100 sessions, not 100 simultaneous turns.

## Record the video

Use Node.js 24 or later, npm, Playwright Chromium and FFmpeg with libx264.
From the root of a clean checkout of this branch, install the dependencies.

```sh
npm ci --prefix packages/product-ui
npm ci --prefix frontend
(cd frontend && npx playwright install chromium)
```

Record from the repository root.

```sh
npm --prefix frontend run demo:overview
```

The silent H.264 video is written to
`frontend/test-results/overview-super-app-review.mp4` at 1920×1080, 30 fps.
Copy it elsewhere before recording again or running other Playwright tests.
The server binds to 127.0.0.1. Set `AO_E2E_PORT` to choose another port
instead of 15513, or `AO_DEMO_CHROMIUM` to use an existing browser executable.

## Timeline

- **00:00–00:22** — The user opens New task and enters “I want a super app.”
  Ten tasks appear and start at different times.
- **00:22–00:28** — Authentication asks how users should sign in. The user
  chooses Email link and the worker resumes.
- **00:28–00:38** — A failed retry test sends Payments back to work.
- **00:38–00:54** — The review of PR #503 shows the code diff. The reviewer
  requests a change to the retry key. The worker adds the store ID and a
  regression test, then the reviewer approves the revision.
- **00:54–01:05** — Payments merges. Notifications has been waiting for
  input. The user types “Order updates only.” and sends the reply.
- **01:05–01:20** — Integration tests finish last. Ten new workers have
  archived automatically, leaving the original 90 sessions.

The first new worker archives at 29.5 seconds and the last at 75 seconds.
The scene uses explicit event times so a replay preserves the same sequence.
The two workers waiting for input cannot complete without their answers.

## What is simulated

Playwright runs the real Overview in dev:web with the sidebar closed. The
recorder mounts a demo-only prompt, questions, review panel, and project
summary from `prototype.tsx`. The user interactions are scripted. Fixture
data from `scene.ts` drives the real session rows, PR icons and counters.
No live models, repositories, payment services or daemon are involved.
The time is compressed. This is a workflow prototype, not a benchmark.

The bottom grid has one dot per session. Blue is working, gray is idle,
orange needs input or approval, purple is unknown and red is exited.
The last ten slots turn green as Super App workers archive. The recorder
checks all five counts, worker identities, both replies, review verdicts,
merge and archive order, sidebar state and the DEMO badge on all 2,400 frames.
