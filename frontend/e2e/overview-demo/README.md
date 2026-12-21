# Overview · 100 agents

Record a 25-second English demo of Agent Orchestrator in dark mode. The real
dev:web renderer displays 100 simulated workers across 10 projects. Playwright
supplies test data through the fake bridge. Recording uses no live sessions,
model calls or GitHub data. This video demonstrates the interface and does
not measure agent throughput.

## Record the video

Use Node.js 24 or later, npm, Playwright Chromium and FFmpeg with libx264.
From the root of a clean checkout of this branch, install the dependencies.

```sh
npm ci --prefix packages/product-ui
npm ci --prefix frontend
(cd frontend && npx playwright install chromium)
```

Run the recorder from the repository root.

```sh
npm --prefix frontend run demo:overview
```

The output is `frontend/test-results/overview-100-en.mp4`, a silent H.264
video at 1920×1080 and 30 fps. Copy it elsewhere before recording again
or running other Playwright tests. The local server binds to 127.0.0.1.
Set `AO_E2E_PORT` if port 15513 is busy. To use an existing Chromium
installation, set `AO_DEMO_CHROMIUM` to the browser executable.

## What the recording shows

`scene.ts` defines the tasks and status changes. `record.ts` drives the
interface and encodes 750 frames. The DEMO badge, captions, pointer and grid
of 100 dots appear only in the video. The counters, filters, review icons
and tooltips are part of Overview.

A clock means a review is required. An eye indicates a review in progress,
a pencil marks requested changes and a check mark indicates approval.

The recorder checks the worker list, counters, review transition and Blocked
filter. All 100 agents start working. The final view shows 62 working,
12 waiting for input, 18 idle and 8 exited. The recorder also checks the
language of each chapter and the DEMO badge in every encoded frame.
