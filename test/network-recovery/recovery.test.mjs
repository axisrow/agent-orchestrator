import test from "node:test";
import assert from "node:assert/strict";
import wake from "./wake.json" with { type: "json" };
import { sweep } from "./model.mjs";

function harness(workers, responses) {
  const calls = [], sends = [];
  const options = {
    failures: structuredClone(workers),
    read: session => workers.find(w => w.session === session),
    journal: { claims: {}, routes: {} },
    random: () => 0.5,
    probe(route) {
      calls.push(route);
      assert.ok(responses.length, "unexpected probe");
      return responses.shift();
    },
    deliver(identity) {
      sends.push(identity);
      return "started";
    },
  };
  return {
    calls, sends, options,
    tick: now => sweep({ ...options, now }),
    restart() { options.journal = JSON.parse(JSON.stringify(options.journal)); },
  };
}

test("three hours asleep, delayed proxy, 100 workers share one check per deadline", () => {
  const workers = Array.from({ length: 100 }, (_, i) => ({
    ...wake, session: "s" + i, task: "t" + i, worktree: "/synthetic/" + i,
  }));
  const h = harness(workers, ["offline", "dns-only", "ready"]);
  const failures = h.options.failures;
  h.options.failures = [];
  assert.deepEqual(h.tick(0), []);
  h.options.failures = failures.concat(failures);
  assert.deepEqual(h.tick(10800), Array(100).fill({
    status: "Waiting for Network", diagnosis: "ENOTFOUND", next: 10803,
  }));
  h.restart();
  h.tick(10802);
  h.tick(10803);
  assert.equal(h.sends.length, 0);
  assert.deepEqual(h.tick(10809), Array(100).fill({ status: "Started" }));
  h.restart();
  h.tick(10900);
  assert.deepEqual(h.calls, Array(3).fill(wake.route));
  assert.deepEqual(h.sends, workers.map(w =>
    [w.session, 7, "turn-9", w.worktree, w.task, wake.route]));
});

test("ordinary disconnect and flapping, independent permanent bad route", () => {
  const h = harness([{ ...wake, at: 1 }, { ...wake, at: 1, session: "bad", route: "bad.invalid" }],
    ["offline", "invalid-host", "dns-only", "offline", "ready"]);
  for (const now of [1, 4, 10]) {
    assert.equal(h.tick(now)[1].status, "Route needs attention");
    assert.equal(h.sends.length, 0);
  }
  h.tick(22);
  assert.deepEqual(h.calls, [wake.route, "bad.invalid", wake.route, wake.route, wake.route]);
  assert.deepEqual(h.sends.map(s => s[0]), [wake.session]);
});

test("backoff caps and stops across restart", () => {
  const h = harness([wake], Array(8).fill("offline"));
  let now = wake.at;
  for (let i = 0; i < 7; i++) {
    const [result] = h.tick(now);
    assert.equal(result.next - now, Math.min(60, 3 * 2 ** i));
    now = result.next;
    h.restart();
  }
  assert.equal(h.tick(now)[0].status, "Route needs attention");
  h.restart();
  h.tick(now + 1000);
  assert.equal(h.calls.length, 8);
  assert.equal(h.sends.length, 0);
});

test("mixed fleet keeps diagnostics independent of PR and blocks only unsafe turns", () => {
  const workers = [
    {}, { state: "working" }, { state: "retrying" }, { outcome: "complete" },
    { payload: { error: "api_error", error_details: "429" } },
    { payload: { error: "unexpected" }, pr: "ready" }, { payload: null },
    { execution: "unknown" }, { authorized: false }, { cancelled: true },
    { dependenciesReady: false }, { quotaReady: false }, { cancelled: undefined },
  ].map((fields, i) => ({ ...wake, session: String(i), ...fields }));
  const h = harness(workers, ["ready"]);
  h.options.failures.push({ ...workers[0], at: 1 }, { ...workers[0], generation: 6 });
  assert.deepEqual(h.tick(wake.at).map(r => r.status).sort(), [
    "Started", "Runtime active", "Runtime active", "Waiting for Input",
    "Unknown Error", "Unverified", ...Array(6).fill("Needs attention"),
  ].sort());
  assert.deepEqual(h.sends.map(s => s[0]), ["0"]);
});

test("reconcile again after probing", () => {
  for (const change of [{ generation: 8 }, { turn: "new" }, { route: "different" },
    { task: "new" }, { worktree: "/other" }, { state: "working" }, { cancelled: true }]) {
    const worker = { ...wake };
    const h = harness([worker], []);
    h.options.probe = () => { Object.assign(worker, change); return "ready"; };
    h.tick(wake.at);
    assert.deepEqual(h.sends, []);
  }
});

test("uncertain delivery or crash leaves a durable claim", () => {
  for (const crash of [true, false]) {
    const h = harness([wake], ["ready"]);
    let calls = 0;
    h.options.deliver = () => {
      calls++;
      if (crash) throw new Error("crash");
      return "accepted";
    };
    if (crash) assert.throws(() => h.tick(wake.at), /crash/);
    else assert.equal(h.tick(wake.at)[0].status, "Delivery unverified");
    h.restart();
    assert.equal(h.tick(wake.at + 1)[0].status, "Delivery unverified");
    assert.equal(calls, 1);
  }
});

test("conflicting evidence for one boundary cannot authorize delivery", () => {
  for (const reverse of [true, false]) {
    const h = harness([wake], []);
    h.options.failures.push({ ...wake, payload: null });
    if (reverse) h.options.failures.reverse();
    assert.deepEqual(h.tick(wake.at), [{ status: "Unverified" }]);
    assert.deepEqual(h.sends, []);
  }
});
