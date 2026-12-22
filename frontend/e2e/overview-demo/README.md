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
`frontend/test-results/overview-availability.mp4` at 1920×1080, 30 fps.
Copy it elsewhere before recording again or running other Playwright tests.
The server binds to 127.0.0.1. Set `AO_E2E_PORT` to choose another port
instead of 15513, or `AO_DEMO_CHROMIUM` to use an existing browser executable.

## Reading the feature labels

Labels describe the named capability in the fork at [40f2b924](https://github.com/axisrow/agent-orchestrator/commit/40f2b92479b6cb89a0195aa1e13437865f38a669). All activity in the recording is simulated.

- **Available in AO** — linked PR and CI tracking, optional feedback to workers, and native reviews. The progress card is a prototype.
- **Demo branch only** — the five worker counters and PR/review icons ([#511](https://github.com/axisrow/agent-orchestrator/issues/511)).
- **Not in AO yet** — group creation and reporting ([#534](https://github.com/axisrow/agent-orchestrator/issues/534)), scheduling ([#512](https://github.com/axisrow/agent-orchestrator/issues/512)), direct replies in Overview ([#535](https://github.com/axisrow/agent-orchestrator/issues/535)), the compact review summary ([#536](https://github.com/axisrow/agent-orchestrator/issues/536)), unattended merge ([#531](https://github.com/axisrow/agent-orchestrator/issues/531)) and safe archiving without termination ([#532](https://github.com/axisrow/agent-orchestrator/issues/532)).

The recording assumes plan approval and merge permission. It does not enable either in AO. AO's internal verdict and the provider's approval are shown separately. The existing opt-in terminate-on-merge policy is distinct from archiving a confirmed idle worker without stopping it.

## Timeline

- **00:00–00:22** — The user opens New task and enters “I want a super app.”
  Ten tasks appear and start at different times.
- **00:22–00:28** — Authentication asks how users should sign in. The user
  chooses Email link and the worker resumes.
- **00:28–00:38** — A failed retry test sends Payments back to work.
- **00:38–00:54** — A short summary shows the payment risk, who acts next
  and whether the user needs to intervene. The worker revises the change,
  the reviewer approves it, then GitHub approval is simulated separately.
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
merge and archive order, and sidebar state. It checks the feature label and DEMO badge throughout the video.
