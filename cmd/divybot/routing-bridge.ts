// Process adapter only (orchid#149). Validation, task selection, the override overlay and route
// resolution are the pinned Harness routing domain (harness#846); this file only wires its pure
// functions to divybot's input. No model id, family or subscription is named here.
const base = new URL(`file://${Deno.cwd()}/`);
const harness = (path: string) => import(new URL(`packages/routing/src/${path}`, base).href);

type Refusal = { status: "refused"; reasonCode: string; problems?: string[]; routingDigest?: string; source?: string };
const refuse = (reasonCode: string, extra: Omit<Refusal, "status" | "reasonCode"> = {}): Refusal =>
  ({ status: "refused", reasonCode, ...extra });

// Harness resolver codes onto divybot's closed refusal vocabulary.
const DISPATCH_REFUSALS: Record<string, string> = {
  "unknown-task": "task-unknown",
  "phase-not-routed": "phase-not-routed",
  "no-available-model": "no-available-model",
  "no-different-family-available": "review-family-unavailable",
  "builder-family-required": "builder-family-unknown",
};
const OVERRIDE_REFUSALS: Record<string, string> = {
  "scope-not-accepted": "override-scope-refused",
  "locked-path": "override-locked-path",
};

async function sha256(text: string): Promise<string> {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return Array.from(new Uint8Array(digest), (x) => x.toString(16).padStart(2, "0")).join("");
}

async function main(): Promise<unknown> {
  const input = JSON.parse(await new Response(Deno.stdin.readable).text());
  const config = await harness("domain/harness-config/config.ts");
  const application = await harness("application/harness-config.ts");
  const defaults = await harness("adapters/default-routing.ts");
  const select = await harness("domain/model-routing/select-task.ts");
  const resolver = await harness("domain/model-routing/resolve.ts");
  const overlay = await harness("domain/model-routing/override.ts");
  const latest = await harness("domain/model-routing/latest.ts");
  const { OPENROUTER_SUBSCRIPTION } = await harness("domain/model-routing/policy.ts");

  // No file: the default document `harness-config init` would write. A file: the strict validator.
  const source = typeof input.configText === "string" ? "file" : "default";
  const text = source === "file" ? input.configText : application.newConfigText(await defaults.readDefaultRoutingText());
  const parsed = config.parseHarnessConfig(text);
  if (!parsed.ok) {
    const problems = parsed.refusal.kind === "invalid"
      ? parsed.refusal.problems.slice(0, 16).map((p: { code: string; path: string }) => `${p.code}@${p.path}`)
      : [parsed.refusal.code];
    // The shipped default always validates; refusing it means the pinned Harness source is broken.
    return refuse(source === "file" ? "routing-config-invalid" : "routing-resolution-failed", { problems, source });
  }
  const routing = parsed.config.routing;
  // The digest names the exact document text the resolver read: the file's bytes at the
  // launch commit, or, with no file, the default document text.
  const routingDigest = await sha256(text);
  const selected = select.selectDispatchTask(routing, input.task === undefined ? {} : { task: input.task }, input.labels ?? []);
  if (!selected.ok) return refuse("task-unknown", { routingDigest, source });
  const head = { source, routingDigest, task: selected.task, taskSource: selected.source };
  if (input.resolve !== true) return { status: "validated", ...head };

  let policy = routing;
  let override: unknown = null;
  if (input.override) {
    const applied = overlay.applyOverride(routing, {
      scope: input.override.scope, patch: input.override.patch,
      evidence: { kind: "worklog", ref: input.override.evidenceRef }, approved: input.override.approved === true,
    });
    if (applied.status === "refused") return refuse(OVERRIDE_REFUSALS[applied.code] ?? "override-invalid", { routingDigest, source });
    if (applied.status !== "applied") return refuse("override-unapproved", { routingDigest, source });
    policy = applied.policy;
    override = { changed: applied.changed, effectiveDigest: await sha256(JSON.stringify(policy)) };
  }

  // The family of the builder that actually ran: the routing model whose exact id or `latest`
  // glob names the builder's launched wire id (the same rule Harness applies to `latest`).
  let builderFamily: string | undefined;
  if (input.phase === "review") {
    const families = new Set<string>();
    for (const entry of Object.values(policy.models) as { family: string; id?: string; latest?: string }[]) {
      const capture = entry.latest === undefined ? null : latest.globCapture(entry.latest, input.builderModel);
      if (entry.id === input.builderModel || (capture !== null && latest.versionOf(capture) !== null)) families.add(entry.family);
    }
    if (families.size !== 1) return refuse("builder-family-unknown", { routingDigest, source });
    builderFamily = [...families][0];
  }
  // divybot keeps no review-round history; Cockpit admission owns the iterate cap and escalation.
  // One completed review admits an iterate round's chain walk; rounds never change which step runs.
  const rounds = input.phase === "iterate" ? { reviews: 1, iterations: 0 } : undefined;
  const resolve = (catalogue: unknown) => resolver.resolveDispatch(policy, {
    task: selected.task, phase: input.phase, catalogue, pace: input.pace ?? {},
    ...(builderFamily === undefined ? {} : { builderFamily }), ...(rounds === undefined ? {} : { rounds }),
  });
  const pick = (r: any) => r.ok
    ? { ok: true, role: r.role, model: r.model, modelId: r.modelId, family: r.family, subscription: r.subscription, skipped: r.skipped.length }
    : { ok: false, reasonCode: DISPATCH_REFUSALS[r.code] ?? "routing-resolution-failed", role: r.role ?? "" };
  // divybot has no trustworthy price tier for an OpenRouter model, so it never offers one as
  // standard-priced. Where the policy refuses the heavy-priced tier, every OpenRouter row is
  // offered as heavy-priced and the Harness guard withholds it: unknown fails closed.
  const unpriced = !policy.openrouter.allowHeavyPriced;
  type Row = { id: string; subscription: string; available: boolean };
  const priced = (rows: Row[]) => rows.map((row) => unpriced && row.subscription === OPENROUTER_SUBSCRIPTION ? { ...row, heavyPriced: true } : row);
  const governed = resolve(priced(input.catalogue));
  // The pick only an unknown price withheld: what the resolver would serve if those rows were
  // standard-priced. divybot refuses a dispatch naming it as openrouter-price-unknown.
  const optimistic = unpriced ? resolve(input.catalogue) : null;
  const priceUnknown = optimistic?.ok && optimistic.subscription === OPENROUTER_SUBSCRIPTION &&
      !(governed.ok && governed.modelId === optimistic.modelId && governed.subscription === optimistic.subscription)
    ? pick(optimistic) : undefined;
  return {
    status: "resolved", ...head, phase: input.phase, override, autoApprove: policy.override.autoApprove,
    ...(builderFamily === undefined ? {} : { builderFamily }),
    governed: pick(governed), unconstrained: pick(resolve(priced(input.unconstrained))),
    ...(priceUnknown === undefined ? {} : { priceUnknown }),
  };
}

let result: unknown;
try { result = await main(); } catch { result = refuse("routing-resolution-failed"); }
console.log(JSON.stringify(result));
