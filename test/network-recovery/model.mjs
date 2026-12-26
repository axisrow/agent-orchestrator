// Offline only. Times are synthetic seconds. A tick represents one daemon sweep.
const identity = w => [w.session, w.generation, w.turn, w.worktree, w.task, w.route];
const key = w => JSON.stringify([w.session, w.generation, w.turn]);
function same(a, b) {
  const current = identity(b);
  return identity(a).every((v, i) => v && v === current[i]);
}

function classify(f, w) {
  if (!w || !same(f, w) || f.at !== w.at || w.outcome === "complete") return "Ignored";
  if (f.event !== "stop-failure" || !f.payload || !Number.isFinite(f.at)) return "Unverified";
  if (f.event !== w.event || f.payload.error !== w.payload?.error ||
      f.payload.error_details !== w.payload?.error_details) return "Unverified";
  const { error, error_details: details } = f.payload;
  if (["rate_limit", "usage_limit"].includes(error) || /\b429\b/.test(details)) return "Waiting for Input";
  if (error !== "api_error" ||
      details !== "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)") {
    return "Unknown Error";
  }
  if (["working", "retrying"].includes(w.state)) return "Runtime active";
  if (w.state !== "idle" || w.outcome !== "unfinished" || w.execution !== "confirmed-stranded" ||
      w.authorized !== true || w.dependenciesReady !== true || w.quotaReady !== true ||
      w.cancelled !== false) return "Needs attention";
  return "Waiting for Network";
}

export function sweep({ now, failures, read, journal, probe, random, deliver }) {
  const routes = new Map();
  const result = new Map();
  const blocked = new Set();
  for (const f of failures) {
    const id = key(f);
    const status = classify(f, read(f.session));
    if (status === "Ignored" || blocked.has(id)) continue;
    if (status !== "Waiting for Network" || journal.claims[id]) {
      blocked.add(id);
      routes.get(f.route)?.delete(id);
      result.set(id, { status: journal.claims[id] ?? status });
      continue;
    }
    if (!routes.has(f.route)) routes.set(f.route, new Map());
    routes.get(f.route).set(id, f);
  }

  for (const [route, group] of routes) {
    if (!group.size) continue;
    const state = journal.routes[JSON.stringify(route)] ??= { attempts: 0, next: now };
    if (!state.failed && now >= state.next) {
      const response = probe(route);
      state.attempts++;
      if (response === "ready") {
        for (const [id, f] of group) {
          const current = read(f.session);
          const status = classify(f, current);
          if (status !== "Waiting for Network") {
            result.set(id, { status });
            continue;
          }
          // Checkpoint before sending. A crash or uncertain receipt cannot replay.
          journal.claims[id] = "Delivery unverified";
          if (deliver(identity(current)) === "started") journal.claims[id] = "Started";
          result.set(id, { status: journal.claims[id] });
        }
        delete journal.routes[JSON.stringify(route)];
        continue;
      }
      state.failed = !["offline", "dns-only"].includes(response) || state.attempts >= 8;
      state.next = now + Math.min(60, 2 ** state.attempts * (1 + random()));
    }
    for (const id of group.keys()) {
      result.set(id, state.failed ? { status: "Route needs attention" } :
        { status: "Waiting for Network", diagnosis: "ENOTFOUND", next: state.next });
    }
  }
  return [...result.values()];
}
