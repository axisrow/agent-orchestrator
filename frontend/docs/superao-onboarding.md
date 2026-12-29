# SuperAO Desktop setup

Start Desktop with `AO_SUPERAO=1` in its launch environment. For development, run
`AO_SUPERAO=1 npm run dev` from `frontend/`. Without the flag Desktop uses standard AO.

SuperAO defaults to `~/.ao/superao/` for the packaged app and
`~/.ao/superao/dev/` for development. Keep `AO_DATA_DIR` and `AO_RUN_FILE`
unset to use these defaults. Explicit overrides still select the daemon data
and run file. Never point them at an existing installation when testing.

On a new profile, choose **This computer** to review local tools. **Check again**
refreshes the daemon report. If required tools are missing, Desktop offers its
existing installer. **Open a local folder** opens the normal project picker.
For a first task, select a Git checkout with a commit and an origin, review the
agent selection, then choose **Create and start** and type the task in the project
chat. The wizard never submits a task. A folder that needs Git preparation can
trigger a separate approval in the project picker.

**Remote hosts** explains the existing Developer mode and sign-in requirements
and offers a link to Settings. Setup does not enable either or connect a host.
**Skip** dismisses setup. Use **Set up SuperAO** on the empty home screen to
repeat it. Closing Desktop mid-setup resumes the same page in the same profile.
To import legacy projects, expand **Import projects from your earlier AO?** on
Home and review the separate import action.

## Regression checks

Run `npm test -- src/main/app-state.test.ts` and
`npm run test:e2e -- superao-onboarding` from `frontend/`. The latter uses
the renderer with a simulated bridge. For native verification use a throwaway
OS account or isolated test home, launch Desktop twice, and confirm the second
launch after Skip shows Home. Repeat with a seeded scratch project and verify
that the wizard stays closed. Do not use a real profile or provider login.
