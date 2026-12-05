# Repository routing (orchid#149, O1)

divybot resolves a routing launch from the target repository's `harness.config.json`
`routing` section (harness#846), read at the launch commit. It does not use the
pinned Harness matrix for these launches. Matrix mode is unchanged for `tier:`/`role:`
launches until O2 removes it.

## Which launches route from the repository

A launch uses repository routing when its `/swarm` brief names `task:`, `phase:` or
`builder-run:`, or when its bound owner grant is a schema-version-2 routing grant.
Every other brief keeps matrix mode, including briefs that rely on profile defaults.
A brief that mixes routing keys with `tier:`, `role:` or `pin:` is refused as
`brief-routing-invalid`.

| `/swarm` key | Meaning |
| --- | --- |
| `task:` | A `routing.tasks` name. If it is absent, the task comes from the issue labels (`tasks.*.labels`) and then `default` (harness#846 rule 10). |
| `phase:` | `build` (the default), `review`, `iterate` or `finalReview`. |
| `builder-run:` | Required for `phase: review` and refused in any other phase. It names the builder run as `orchid-<64 hex>`, a dispatched run of the same target repository. The builder's family is the family of the routing model whose exact `id`, or whose `latest` glob, matches the model that run launched. |
| `harness:`, `model:`, `effort:` | The route the dispatch names. It must equal the resolved route exactly. |

## Resolution

1. **Read.** divybot reads `harness.config.json` at the launch commit: the commit a v2
   grant approved, otherwise the optional `matrix.target_revisions` pin, otherwise the
   default-branch head. With no file, it uses the default document that
   `harness-config init` writes. A file that fails the Harness validator, or whose bytes
   are not valid UTF-8, is refused as `routing-config-invalid`. A file that cannot be read
   is refused as `routing-config-unavailable`; an unreadable file is never treated as absent.
2. **Resolve.** The pinned Harness routing domain validates the file, selects the
   task, applies any override (`applyOverride`) and resolves the chain (`resolveDispatch`).
   It runs in a Deno child process from `matrix.source` at `matrix.revision`, with the
   same source checks as the matrix bridge. divybot copies no schema and no resolution
   logic. Its inputs are:
   - **Catalogue.** One row per model in the private `routing` configuration below.
     A row is available when the governor admits its transport now, the target allows
     the transport, and, for OpenCode, the provider has a free pool slot.
   - **Pace.** For each subscription served by a metered transport, the governor reports
     `ahead` or `not-ahead`. Pace is `unknown` when the meter is unread, stale, thin, or
     when there is no meter at all. Unknown counts as not ahead.
   - **Builder family.** Needed for a review only. The first review always uses a
     family different from the builder that actually ran. When no such entry is
     available, the review is refused as `review-family-unavailable`, never downgraded.
   - **Rounds.** An iterate round is resolved as following one completed review.
     Cockpit admission owns the iterate cap and escalation.
3. **Compare.** The resolved harness, model and effort must equal the dispatch's.
   Fields the dispatch omits are not filled in. Without a grant, any difference is
   refused as `route-mismatch`. divybot never re-routes.

Routing v1 has no effort. The route effort is therefore `provider_default`: the CLI
receives no effort flag, and the dispatch must omit `effort:` or name
`provider_default`. Any other effort needs an `env` override grant.

When the step that would serve the launch is withheld only by quota or provider
capacity, the refusal is `quota-unavailable`, as in matrix mode.

### OpenRouter price

Harness withholds an OpenRouter row that is heavy-priced when the policy sets
`openrouter.allowHeavyPriced: false`, which is also the default document's value.
divybot has no trustworthy price tier for any OpenRouter model, so it never offers one as
standard-priced. When the final policy refuses heavy-priced models, every OpenRouter row is
offered as heavy-priced, and the Harness guard withholds it. The chain then moves on, as it
does for any heavy-priced row.

A dispatch that names the OpenRouter route that only this unknown price withheld is refused
as `openrouter-price-unknown`. When the policy allows heavy-priced models, price does not
matter and OpenRouter rows are offered as they are.

## Private `routing` configuration

The repository file names subscriptions and their order. It never says which transport
serves a subscription. That mapping is divybot's own discovery, configured in the
private dispatcher configuration:

```json
{
  "routing": {
    "subscriptions": {
      "<ROUTING_SUBSCRIPTION>": {
        "harness": "<claude|codex|agy|opencode>",
        "provider": "<PROVIDER_ID>",
        "models": ["<WIRE_MODEL_ID>"]
      }
    }
  }
}
```

Keys are exact and unknown fields are refused. No model id is compiled into divybot.
OpenCode rows launch as `<provider>/<model>`. OpenRouter (provider `openrouter`) is served
only under the subscription name `openrouter`, and that name serves only OpenRouter. That
is the subscription the policy's `openrouter` settings apply to. With no `routing` block, routing launches
have an empty catalogue and are refused as `no-available-model`. When the block is
present, `divybot matrix validate` also requires the Harness routing sources in
`matrix.source`.

## Owner grants, schema version 2

A v2 install request replaces `tier` and `role` (and the approval's `matrix_revision`)
with:

| Field | Meaning |
| --- | --- |
| `routing` | `{commit, routing_digest}`: the file's commit, and the SHA-256 (lowercase hex) of the exact document text at that commit. With no file, the digest is of the default document text. |
| `task`, `phase` | The approved task and phase. The brief must not name another. |
| `override` | `{source, id, patch_digest, decision_digest, auto_approved}`, plus `patch` for `project` and `run`. |

Per source:

- **`env`.** `id`, `patch_digest` and `decision_digest` are `null` and `auto_approved`
  is `false`. `ownerNativeOverride` carries the owner's route, as today. The file must
  still validate at the commit, match the digest and select the task. The dispatch must
  name the owner route.
- **`project`, `run`.** `ownerNativeOverride` is absent or `null`. `patch` is the exact
  patch JSON text and `patch_digest` is its SHA-256. The patch is applied with Harness
  `applyOverride` to the file at the commit, and refusals are mapped as follows:
  - a scope the file does not list: `override-scope-refused`;
  - a locked path: `override-locked-path`;
  - any other overlay refusal: `override-invalid`.

  Exactly one approval is required. Either `auto_approved: true`, which applies only
  when the file sets `override.autoApprove: true`, or a `decision_digest`. Otherwise
  the grant is refused as `override-unapproved`. The resolved route must then match
  the dispatch.

A digest that differs from the file at the commit is refused as
`routing-digest-mismatch`. A LIVE answer to a v2 install is `schema_version: 2` and
echoes `routing`, `task` and `phase`. It carries `route` only for `env`, and its
`target_revision` is the routing commit. Every other answer keeps the v1 shape. Version
1 requests, records and answers are unchanged.

## Records

`binding.json` (`Routing`) and `receipt.json` (`routing`) both record the following:

- `source` (`file` or `default`) and `commit`;
- `routingDigest`;
- `task`, `taskSource` (`explicit`, `labels`, `default` or `grant`) and `phase`;
- the resolved `role` and logical `model`;
- `builderFamily`, for a review;
- the grant `override`, with the effective digest of the overlaid policy.

`receipt.json` keeps schema version 1 and its fixed unknown-observation vocabulary. Its
`resolution.sourceRepository` is `harness-config`, or `orchid-owner-override` for an
`env` route. `dispatch.json` names the same source, with no matrix revision.

## Refusal codes

The new reasons are listed below. Like the source-repository refusals, they are posted as
notices only. They are not published as launch state until the Harness reader's closed
vocabulary includes them.

- `routing-config-invalid`, `routing-config-unavailable`, `routing-resolution-failed`
- `route-mismatch`, `task-unknown`, `phase-invalid`, `phase-not-routed`, `no-available-model`
- `review-family-unavailable`, `builder-family-unknown`, `builder-run-invalid`
- `routing-digest-mismatch`, `override-scope-refused`, `override-locked-path`, `override-unapproved`
- `openrouter-price-unknown`

## Pinned Harness

The routing domain is consumed from `matrix.source` at `matrix.revision`, the same
checkout the matrix bridge reads. That revision must contain harness#846 (merged in
harness#847). The launch path only reads that local checkout and never fetches Harness.

The tests import the same domain from `ROUTING_HARNESS_SOURCE`, which must be a clean
checkout at the commit in `cmd/divybot/testdata/routing/harness-revision`. They never
fetch it themselves. Without the variable they skip, except under `CI`, where they fail.
CI prepares the checkout once per job with a bounded fetch. Locally, from the repository
root:

```sh
export ROUTING_HARNESS_SOURCE="$(python3 scripts/fetch-routing-harness.py "$(mktemp -d)")"
```
