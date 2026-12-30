-- +goose Up
-- task_role records the spawn-time task role (implementation default, qa)
-- durably: ports.SpawnConfig.TaskRole travels with the task and is not
-- otherwise persisted, and issue duplicate admission needs to tell a QA
-- session row from a development holder after a restart. Spawn-fixed like
-- review_only: no UPDATE path can change it.
ALTER TABLE sessions ADD COLUMN task_role TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE sessions DROP COLUMN task_role;
