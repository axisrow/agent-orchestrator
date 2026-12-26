#!/usr/bin/env node
// Offline replay of synthetic AO session snapshots. No daemon or provider access.
import { readFileSync } from "node:fs";
import { stripVTControlCharacters } from "node:util";

const reasons = new Map([
  [1302, "rate_limit"],
  [1308, "usage_limit"],
  [1311, "model_unavailable"],
]);

function refusal({ code, providerCode, reason, class: errorClass }, source) {
  if (code !== 429) return;
  // Mirror domain.TurnRefusalReason without forwarding arbitrary fixture text.
  if (![...reasons.values()].includes(reason)) {
    reason = ["rate_limit", "usage_limit"].includes(errorClass) ? errorClass : "unknown";
  }
  if (!Number.isInteger(providerCode) || providerCode < 1000 || providerCode > 9999) {
    return { source, httpStatus: code, reason };
  }
  return { source, httpStatus: code, providerCode, reason: reasons.get(providerCode) ?? reason };
}

// A terminal row break may split a token or replace a space between words.
// Only row breaks can interrupt a token, never a literal space.
const wrappedPrefix = ["API", "Error:", "Request", "rejected", "(429)"]
  .map((word) => [...word].join("\\n*").replace(/[()]/g, "\\$&"))
  .join("\\s+");
const bannerPattern = new RegExp(
  String.raw`^${wrappedPrefix}\s*·\s*\[((?:\n*\d){4})\n*\]\s*\[[^\]]+\]`,
  "i",
);

function parseBanner(text, source) {
  const match = bannerPattern.exec(text.trim());
  if (match) return refusal({ code: 429, providerCode: Number(match[1].replaceAll("\n", "")) }, source);
}

// Follow stateaudit's composer boundary. Only consider the last answer,
// never a quoted error in a tool result or an earlier turn.
function inspect(screen) {
  if (typeof screen !== "string") return { terminal: "unreadable" };
  const lines = stripVTControlCharacters(screen).split("\n").map((line) => line.trim()).filter(Boolean);
  if (!lines.length) return { terminal: "empty" };
  const prompt = lines.findLastIndex((line) => line.startsWith("❯"));
  if (prompt < 0) return { terminal: "unverified" };
  const before = lines.slice(0, prompt);
  const last = before.findLastIndex((line) => /^[❯⏺]/.test(line));
  const frame = before.slice(Math.max(0, last));
  if (/esc to interrupt/i.test(lines.slice(prompt + 1).join(" ")) || /esc to interrupt/i.test(frame.join(" "))) {
    return { terminal: "readable", running: true };
  }
  const banner = frame.join("\n").replace(/^⏺\s*/, "");
  return { terminal: "readable", failure: parseBanner(banner, "terminal") };
}

// A transcript fixture is ordered oldest first. An explicit successful
// boundary supersedes any banner left on screen. Never echo message content.
function latestBoundary(transcript) {
  for (let i = transcript.length - 1; i >= 0; i--) {
    const row = transcript[i];
    if (row.type !== "assistant") continue;
    if (row.isApiErrorMessage) {
      const text = row.message.content.filter((part) => part.type === "text").map((part) => part.text);
      return { failure: parseBanner(text.join(" "), "transcript") };
    }
    if (row.message.stop_reason === "end_turn") return { success: true, at: Date.parse(row.timestamp) };
  }
}

function inventory({ id, harness, screen, turnFailure, transcript = [] }) {
  if (typeof id !== "string" || !id) throw new Error();
  if (harness !== "claude-code") return { sessionId: id, reason: "unsupported" };
  const { terminal, running, failure } = inspect(screen);
  const row = { sessionId: id, terminal };
  const boundary = latestBoundary(transcript);
  // turnFailure is the daemon's current, already cleared-on-success record.
  const stored = turnFailure && refusal(turnFailure, "turnFailure");
  if (stored && !(boundary?.success && boundary.at > Date.parse(turnFailure.at))) {
    return { ...row, ...stored };
  }
  if (boundary?.success || running) return { ...row, reason: "no_visible_quota_error" };
  // A current HTTP error or assistant API error ends the previous turn,
  // even when the new error has no quota classification.
  const code = turnFailure?.code;
  const hasStatus = Number.isInteger(code) && code >= 400 && code < 600;
  const current = boundary ? boundary.failure : failure;
  if (!hasStatus && current) return { ...row, ...current };
  return { ...row, reason: terminal === "readable" ? "no_visible_quota_error" : "unverified" };
}

if (process.argv.slice(2).join(" ") !== "quota list --json") {
  console.error("Usage: node ao.mjs quota list --json < synthetic.json");
  process.exitCode = 2;
} else {
  try {
    const { sessions } = JSON.parse(readFileSync(0, "utf8"));
    console.log(JSON.stringify({ rows: sessions.map(inventory) }));
  } catch {
    console.error("Invalid synthetic inventory");
    process.exitCode = 1;
  }
}
