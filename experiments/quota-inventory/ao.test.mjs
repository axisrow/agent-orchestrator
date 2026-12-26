import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { test } from "node:test";

const banner = "API Error: Request rejected (429) · [1302][Rate limit reached for requests][PRIVATE_ID]";
const rule = "─".repeat(50);
const viewport = (text) => `❯ synthetic task\n⏺ ${text}\n✻ Worked for 1m\n${rule}\n❯ \n${rule}`;
const failure = {
  type: "assistant",
  isApiErrorMessage: true,
  message: { content: [{ type: "text", text: banner }] },
};
const success = { type: "assistant", message: { stop_reason: "end_turn" } };

function run(input) {
  const result = spawnSync(process.execPath, ["ao.mjs", "quota", "list", "--json"], {
    cwd: import.meta.dirname, input, encoding: "utf8",
  });
  assert.doesNotMatch(result.stdout + result.stderr, /PRIVATE_ID|synthetic task|API Error/);
  return result;
}

function list(...sessions) {
  const result = run(JSON.stringify({
    sessions: sessions.map((s, i) => ({ id: "worker-" + i, harness: "claude-code", ...s })),
  }));
  assert.equal(result.status, 0, result.stderr);
  const { rows } = JSON.parse(result.stdout);
  assert.deepEqual(rows.map((r) => r.sessionId), sessions.map((_, i) => "worker-" + i));
  return rows;
}

test("idle worker with a wrapped or unwrapped refusal, no reset", () => {
  for (const text of [banner, banner.replace("for requests", "for\nrequests"), banner.replace("for requests", "for\n  requests")]) {
    const [row] = list({ activity: { state: "idle" }, screen: viewport(text) });
    assert.deepEqual(row, {
      sessionId: "worker-0", terminal: "readable", reason: "rate_limit",
      source: "terminal", httpStatus: 429, providerCode: 1302,
    });
  }
});

test("missing and empty evidence cannot certify a clean terminal", () => {
  const rows = list({ screen: null }, { screen: " \n" }, { screen: viewport("Done") });
  assert.deepEqual(rows.map((r) => [r.terminal, r.reason]), [
    ["unreadable", "unverified"], ["empty", "unverified"], ["readable", "no_visible_quota_error"],
  ]);
});

test("current structured cause wins, with a single sanitized record per worker", () => {
  const [stored, journal] = list(
    { turnFailure: { code: 429, providerCode: 1302 }, transcript: [failure], screen: viewport(banner) },
    { transcript: [failure] },
  );
  assert.equal(stored.source, "turnFailure");
  assert.equal(journal.source, "transcript");
  for (const row of [stored, journal]) assert.equal(row.reason, "rate_limit");
});

test("success, a newer prompt, a newer answer or active work displaces a stop", () => {
  const rows = list(
    { transcript: [failure, success], screen: viewport(banner) },
    { screen: viewport(banner + "\n❯ retry\nDone") },
    { screen: viewport(banner + "\n⏺ Done") },
    { screen: viewport(banner) + "\nesc to interrupt" },
    { screen: viewport("Bash(example)\n  ⎿ " + banner) },
  );
  for (const row of rows) assert.equal(row.reason, "no_visible_quota_error");
});

test("other causes stay distinct", () => {
  const rows = list(...[1308, 1311, 9999].map((code) => ({ screen: viewport(banner.replace("1302", code)) })));
  assert.deepEqual(rows.map((r) => r.reason), ["usage_limit", "model_unavailable", "unknown"]);
});

test("invalid input fails without leaking content", () => {
  assert.equal(run('{"PRIVATE_ID":').status, 1);
});

test("only a later successful boundary clears a timestamped StopFailure", () => {
  const turnFailure = { code: 429, providerCode: 1302, at: "2026-01-01T10:00:00Z" };
  const rows = list(...["09", "11"].map((hour) => ({
    turnFailure,
    screen: viewport(banner),
    transcript: [{ ...success, timestamp: `2026-01-01T${hour}:00:00Z` }],
  })));
  assert.deepEqual(rows.map((r) => r.reason), ["rate_limit", "no_visible_quota_error"]);
});

test("untrusted structured fields cannot echo a request ID", () => {
  const [row] = list({ turnFailure: { code: 429, providerCode: "PRIVATE_ID", reason: "PRIVATE_ID" } });
  assert.equal(row.reason, "unknown");
  assert.equal(row.providerCode, undefined);
});

test("wrapping between provider brackets preserves the refusal", () => {
  const [row] = list({ screen: viewport(banner.replace("][Rate", "]\n  [Rate")) });
  assert.deepEqual([row.reason, row.httpStatus, row.providerCode], ["rate_limit", 429, 1302]);
});

test("a current non-quota failure supersedes a stale terminal refusal", () => {
  const serverError = {
    ...failure,
    message: { content: [{ type: "text", text: "API Error: 500 PRIVATE_ID" }] },
  };
  const rows = list(
    { screen: viewport(banner), turnFailure: { code: 503 } },
    { screen: viewport(banner), transcript: [failure, serverError] },
  );
  assert.deepEqual(rows.map((r) => r.reason), ["no_visible_quota_error", "no_visible_quota_error"]);
});

test("structured 429 accepts only known reasons and limit classes without a provider code", () => {
  const rows = list(...[
    { reason: "rate_limit", class: "rate_limit" },
    { reason: "model_unavailable" },
    { reason: "unknown", class: "usage_limit" },
    { class: "PRIVATE_ID" },
  ].map((fields) => ({ turnFailure: { code: 429, ...fields } })));
  assert.deepEqual(rows.map((r) => r.reason), ["rate_limit", "model_unavailable", "usage_limit", "unknown"]);
  for (const row of rows) assert.equal(row.providerCode, undefined);
});

test("panel wraps anywhere inside the provider code preserve all four digits", () => {
  // The assistant bullet and following space occupy the first two columns.
  const widths = [39, 40, 41, 42, 43, 44, 50, 80];
  const rows = list(...widths.map((width) => {
    const cut = width - 2;
    return { screen: viewport(banner.slice(0, cut) + "\n  " + banner.slice(cut)) };
  }));
  assert.deepEqual(
    rows.map((row, i) => [widths[i], row.reason, row.httpStatus, row.providerCode]),
    widths.map((width) => [width, "rate_limit", 429, 1302]),
  );
});

test("a literal space inside a provider code is not a panel wrap", () => {
  const [row] = list({ screen: viewport(banner.replace("1302", "13 02")) });
  assert.equal(row.reason, "no_visible_quota_error");
});

test("repeated physical wraps preserve the entire 429 banner prefix", () => {
  // Start below 20 to exercise breaks inside API, Error and Request as well.
  const widths = Array.from({ length: 98 }, (_, i) => i + 3);
  const rows = list(...widths.map((width) => {
    const lines = [];
    for (let i = 0; i < banner.length; i += width - 2) {
      lines.push(banner.slice(i, i + width - 2));
    }
    return { screen: viewport(lines.join("\n  ")) };
  }));
  const missed = widths.filter((_, i) => rows[i].reason !== "rate_limit" ||
    rows[i].httpStatus !== 429 || rows[i].providerCode !== 1302);
  assert.deepEqual(missed, []);
});

test("literal spaces inside HTTP status and words remain invalid", () => {
  const rows = list(...["(4 29)", "(42 9)", "( 429)"].map((status) => ({
    screen: viewport(banner.replace("(429)", status)),
  })), { screen: viewport(banner.replace("rejected", "rej ected")) });
  for (const row of rows) assert.equal(row.reason, "no_visible_quota_error");
});
