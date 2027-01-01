// Offline SQL contract fixture: node --test run_quota_journal.test.mjs (Node 22.14+).
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { DatabaseSync } from "node:sqlite";
import test from "node:test";

const read = path => readFileSync(new URL("../" + path, import.meta.url), "utf8");
const [up, down] = read("migrations/20261231180143819_run_quota_journal.sql").split("-- +goose Down");
const queries = read("queries/run_quota_journal.sql").split("-- name: ").slice(1);

test("native receipts survive restart; quota stays shared", t => {
  const dir = mkdtempSync(join(tmpdir(), "journal-"));
  const file = join(dir, "test.db");
  let db = new DatabaseSync(file);
  t.after(() => {
    db.close();
    rmSync(dir, { recursive: true });
  });
  const sql = name => db.prepare(queries.find(q => q.startsWith(name + " ")).split("\n").slice(1).join("\n"));
  db.exec(up);
  db.exec(`
    CREATE TABLE usage_bindings(id INTEGER, session_id TEXT, harness TEXT);
    INSERT INTO usage_bindings VALUES (1,'s','codex'),(2,'s','codex'),(3,'other','codex');
    CREATE TABLE model_usage_events(id INTEGER, binding_id INTEGER, source_event_key TEXT,
      model_id TEXT, input_tokens INTEGER, cached_input_tokens INTEGER, output_tokens INTEGER,
      usage_measurement_kind TEXT);
    INSERT INTO model_usage_events VALUES
      (1,1,'key','actual',40,10,NULL,'native_reported'),
      (2,2,'key','actual',40,10,NULL,'native_reported'),
      (3,1,'estimate','actual',90,0,1,'ao_estimated'),
      (4,3,'other','actual',20,0,1,'native_reported');
  `);
  const start = (id, session) => sql("StartJournalRun").run(id, session, "task", "project",
    "785", "abc", "worker", "codex", "p", "acct", "configured", "high", null, null, 11);
  start("one", "s");
  start("two", "other");
  const record = id => sql("RecordJournalRunTokens").run("one", id).changes;
  assert.equal(record(1), 1);
  assert.equal(record(3), 0);
  assert.equal(record(4), 0);
  sql("FinishJournalRun").run(19, "done", "checkpoint", "actual", "medium", "one");
  const sample = (id, overrides = {}) => {
    const { provider, account, window, at, reset, source, freshness, used } = {
      provider: "p", account: "acct", window: "weekly", at: 20, reset: 100,
      source: "fixture", freshness: "fresh", used: 400, ...overrides
    };
    return sql("RecordJournalQuotaSample").run(id, provider, account, window, at, reset,
      source, freshness, used).changes;
  };
  sample("before", { at: 10, used: 300 });
  db.close();
  db = new DatabaseSync(file);
  assert.equal(start("one", "s").changes, 0);
  assert.equal(record(2), 0);
  const run = sql("GetJournalRun").get("one");
  assert.equal(run.actual_model, "actual");
  assert.equal(run.configured_model, "configured");
  assert.equal(run.checkpoint_id, "checkpoint");
  const tokens = sql("ListJournalRunTokens").all("one");
  assert.equal(tokens.length, 1);
  assert.equal(tokens[0].input_tokens, 40);
  assert.equal(tokens[0].output_tokens, null);
  assert.equal(sample("before"), 0);
  sample("after");
  const interval = id => sql("GetJournalQuotaInterval").get("before", id);
  assert.equal(interval("after").shared_delta_bps, 100);
  assert.equal(interval("after").individual_percentage, "unknown");
  const participants = () => sql("ListJournalIntervalRuns").all("before", "after").map(r => r.run_id);
  assert.deepEqual(participants(), ["one", "two"]);
  for (const [i, change] of [{ reset: 200 }, { at: 100 }, { used: 200 }, { account: "switch" },
    { provider: "other" }, { window: "daily" }, { account: null }, { used: null },
    { freshness: "stale" }, { freshness: "unknown" }, { reset: null }, { at: 9 }].entries()) {
    sample(String(i), change);
    assert.equal(interval(String(i)).shared_delta_bps, null);
  }
  sql("FinishJournalRun").run(20, "done", null, null, null, "two");
  sample("outside", { at: 30, used: 500 });
  assert.equal(sql("GetJournalQuotaInterval").get("after", "outside").attribution, "shared");
  db.exec(down);
});
