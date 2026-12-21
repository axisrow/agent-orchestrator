# Overview · One prompt, ten new agents

A 60-second English video of Agent Orchestrator. Nine projects already have
90 active workers. The user clicks **New task**, types **I want a super app.**
and clicks **Start task**. The orchestrator plans ten tasks and launches ten
more workers. The demo follows Payments PR #503 through a failed retry test,
a fix, a passing test run, review, approval, merge and automatic archiving.
All ten new workers close. The original 90 keep working.

## Run locally

Use Node.js 24 or later, npm, Playwright Chromium and FFmpeg with libx264.
From the root of a clean checkout of this branch, install the dependencies.

```sh
npm ci --prefix packages/product-ui
npm ci --prefix frontend
(cd frontend && npx playwright install chromium)
```

Record the video from the repository root.

```sh
npm --prefix frontend run demo:overview
```

The silent H.264 video is saved to `frontend/test-results/overview-super-app.mp4`
at 1920×1080, 30 fps. Copy it elsewhere before recording again or running
other Playwright tests. The server binds to 127.0.0.1. Set `AO_E2E_PORT` to
choose a port other than 15513, or `AO_DEMO_CHROMIUM` to point to a local
Chromium executable.

## How it works

The recorder loads the real Overview in dev:web with the sidebar closed.
It injects a demo-only New task dialog, a planning view, progress details
and a final summary from `prototype.tsx`. The English prompt triggers a
scripted scenario. The prototype is loaded only during recording.

`scene.ts` supplies deterministic, simulated snapshots to the fake bridge.
The timeline is compressed. No real model, daemon, GitHub or payment service
is used. The scenario demonstrates a proposed workflow, not a benchmark.
The DEMO footer, worker grid and cursor are video annotations. The last
row of the grid tracks the ten new workers, turning green as they archive.

`record.ts` checks the prompt, worker IDs, counts, PR states, sidebar and
archive. It assembles 1,800 frames and checks the DEMO badge in the MP4.
