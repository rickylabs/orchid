# Build and validate matrix configuration

`divybot matrix build` prepares a new private configuration file and runs issue policy
preflight. `divybot matrix validate` checks an existing file before dispatch. Both exit
before coordinator construction: no queue polling, host access, credential sync, launch,
receipt reservation or GitHub write. They reuse the Go types and `briefDigest` in
`cmd/divybot/matrix.go` and the same pinned Harness bridge used by dispatch.

## Template

The `matrix` block in [`divybot.example.json`](../cmd/divybot/divybot.example.json)
is deliberately placeholder-only. Replace placeholders in private operator configuration;
never commit the resolved file. Copying the example unchanged is not a working deployment.

```json
{
  "matrix": {
    "source": "<ABSOLUTE_CLEAN_HARNESS_CHECKOUT>",
    "revision": "<FULL_HARNESS_COMMIT>",
    "receipt_root": "<ABSOLUTE_PRIVATE_RECEIPT_DIRECTORY>",
    "target_revisions": {},
    "pins": {},
    "grants": []
  }
}
```

`source` must be a clean checkout, including no untracked files, with the first-party
runtime files and Deno available. `revision` is its exact lowercase 40-character HEAD.
A target needs no pinned commit: a launch starts from the repository's default-branch head,
read at launch (`gh api repos/<TARGET_REPOSITORY>/commits/HEAD --jq .sha`) and recorded as
`BaseRevision` in the run's private `binding.json`; owner worklog entries are read at that
commit. An entry in `target_revisions` is an optional pin that overrides the head; it must be
a full lowercase commit. `receipt_root` must already exist, mode 0700,
outside any Git worktree, with no symlink aliases. Config and output directories are private.

`pins` and `grants` may be empty. There is **no unconditional grant requirement** for an
ordinary matrix-selected route. The issue/profile must still supply valid tier and role.
A brief that names `task:`, `phase:` or `builder-run:` is not matrix-selected: it is
resolved from the target repository's `harness.config.json`, see
[repository routing](repository-routing.md). Its transports and served models come from
the private top-level `routing` block.
Privileged tiers require matching authority, and a pin that deviates from the selected route
requires the existing trusted owner override. The builder creates neither authority nor
pin defaults. Existing pins, grants and source/target revision pins are preserved; mismatched
source pins are refused rather than silently advanced.

## Build the binary and a candidate

In the Orchid checkout containing these commands:

```sh
go build -trimpath -o "$PRIVATE/divybot" ./cmd/divybot
"$PRIVATE/divybot" matrix build \
  -config "$CONFIG" \
  -source "$NETSCRIPT_CHECKOUT" \
  -receipt-root "$RECEIPT_ROOT" \
  -issue "$INBOX_ISSUE_NUMBER" \
  -target "$TARGET_REPOSITORY" \
  -out "$PRIVATE/candidate.json"
```

All variables are operator-supplied placeholders. `$PRIVATE` and `$RECEIPT_ROOT` are existing
absolute private directories (0700) outside Git; `$CONFIG` is a private copy of the dispatcher
configuration. `$TARGET_REPOSITORY` must match a configured target. Build works with the legacy
configuration that has no matrix block; do not first insert literal template placeholders.
If preparing an existing matrix block, keep valid pins or deliberately remove only the pins
you intend to resolve again from the private input copy.

The command canonicalizes the checkout location, reads `git rev-parse HEAD`, verifies clean
source, and writes no target pins (existing optional pins are retained). It fetches the entire
inbox issue using `gh issue view --json id,number,title,body`, reads its profile at the Harness
profile revision, then invokes the real bridge. GitHub access is read-only. Native
transport eligibility is hypothetical during this check; it is not a quota observation.

The candidate is created exclusively with mode 0600; an existing output file is never
overwritten. The complete configuration is preserved, including unrelated extension keys;
only its matrix block changes. Resolved paths, identities, pins and digests go to that private
file, never stdout. The original configuration, dispatcher state and running process stay
untouched. The operator reviews and applies the candidate separately.

## Build a brief-bound grant, when required

Add `-grant-input "$PRIVATE/grant-input.json"` to the build command. This input is a
`MatrixGrant` with `issue_id`, `repo` and `brief_digest` **omitted**; the builder fills those
three from the fetched issue and chosen configured target. A minimal privileged grant input is:

```json
{
  "tier": "<PRIVILEGED_WORKLOAD_TIER>",
  "role": "<DELEGATION_ROLE>",
  "authorization": {
    "authorizer": "<ALLOWED_AUTHORIZER>",
    "rationale": "<RECORDED_AUTHORIZATION_RATIONALE>"
  }
}
```

The actual allowed authorizers are `owner` and `milestone_coordinator`. Supply authority
already granted by that person; this command does not grant permission. For a deviating named
pin, configure `pins` privately and include `ownerMatrixOverride` in the grant input:

```json
{
  "pin": "<CONFIGURED_PIN_NAME>",
  "authorizer": "<OWNER_AUTHORIZER>",
  "rationale": "<RECORDED_OVERRIDE_RATIONALE>",
  "worklogPath": "<REPOSITORY_RELATIVE_WORKLOG_FILE>",
  "route": { "model": "<AUTHORIZED_LOGICAL_MODEL>", "effort": "<AUTHORIZED_EFFORT>" }
}
```

That object is the value of `ownerMatrixOverride`, not a standalone grant. Its authorizer must
be `owner`; `pin` names the configured pin, whose values must match the authorized route.
The exact first-party owner-override worklog entry must already exist at the target's base
commit (its pin, or the default-branch head).
Issue prose cannot create it. Privileged-tier authorization is a separate requirement.

The builder calls production `briefDigest`: SHA-256 of `json.Marshal` of the Go struct with
`Title` followed by `Body`. Go escaping, complete body, trailing newlines and text after any
fence are included. Do not calculate this with shell concatenation, `jq`, Python JSON defaults,
or a shortened prompt. Old grants are retained; a matching current grant is not duplicated.
An edited issue needs a new matching grant if its route requires authority.

## Validate before applying

```sh
"$PRIVATE/divybot" matrix validate \
  -config "$PRIVATE/candidate.json" \
  -issue "$INBOX_ISSUE_NUMBER" \
  -target "$TARGET_REPOSITORY"
```

Exit 0 means configuration and selected-issue policy preflight passed. Exit 2 names a fixed
field and reason, such as `matrix.revision: full-lowercase-commit-required`; no input values
or subprocess diagnostics are echoed. Duplicate/unknown matrix JSON fields, missing source,
dirty or mismatched revisions, unsafe receipt roots, malformed optional target pins, malformed grants,
and selected-issue authorization/profile errors refuse. Arbitrary model/effort policy remains
owned by the pinned Harness source. Unused pins/grants receive structural checks; selected
issue policy is resolved by the bridge unless a matching owner-native grant selects the route.

For an Eric-authorized native selection, use the existing grant builder with this private input:

```json
{
  "tier": "<WORKLOAD_TIER_FOR_BUDGET_CONTEXT>",
  "role": "<WORKER_ROLE>",
  "ownerNativeOverride": {
    "authorizer": "eric",
    "rationale": "<RECORDED_OWNER_SELECTION_RATIONALE>",
    "route": {
      "harness": "<NATIVE_ADAPTER>",
      "provider": "<EXACT_PROVIDER>",
      "model": "<EXACT_NATIVE_MODEL>",
      "effort": "provider_default"
    }
  }
}
```

All four route fields are required; `provider_default` requests the native default without
passing a literal default effort flag. Current adapters are Claude, Codex, AGY and OpenCode.
An OpenCode model must include the exact provider prefix, which must match `provider` and
any explicit issue router. A matching owner-native grant is selected before the matrix, without
model catalog membership, a new model list or a matrix worklog requirement. Eric's standing
delegation authorizes recording the selection on his behalf. Keep this grant operator-owned;
an issue-body authorizer is not authority. The builder still fills and binds the entire issue
identity/digest, and conflicting explicit model/effort/tool values refuse.

Validation remains read-only and does not claim native catalog availability, physical capacity,
quota headroom, goal delivery or observed completion. Dispatch uses all existing physical and
budget checks. The owner authorization and native route are synced to the private reservation
before launch; owner provenance does not claim Harness selected a catalog model. No live config
change, deploy or dispatch is part of a source PR.

For structural/source checks alone, omit both `-issue` and `-target`. The output explicitly
marks issue authorization and profile policy as unchecked. With or without an issue, **live
quota, actual host placement and launch are unchecked**. No native session evidence is
manufactured. A valid config cannot promise live admission, and an evaluator still refuses
with `observer-unavailable`.

## Negative controls

`TestMatrixConfigCLI` uses the real bridge against a synthetic committed source and a
read-only GitHub fixture. It builds a private candidate, checks the complete grant digest,
validates it, refuses an existing output file, then refuses the same legacy input without
its matrix block and names each required field. Additional tests reject ambiguous JSON,
invalid authority and pins, and prove body changes cannot reuse a grant. Fixtures contain
invented data only; no live source output or operator configuration is published.

## Optional receipt ownership

`matrix.receipt_owner_uid` and `matrix.receipt_owner_gid` are optional numeric Unix IDs.
Set both in private configuration, or omit both to retain existing creator ownership.
The builder preserves them and the validator rejects partial, negative or sentinel IDs.
No owner is inferred from a host, repository or issue, and no IDs are shipped as defaults.

With an owner configured, a reservation is renamed into a hidden staging name, every new
file and reservation directory receives that owner, then the final `record` name is
published. Directory modes stay 0700 and files stay 0600. Failed transfer publishes no
record; an empty reservation fence remains to prevent automatic duplicate launches.
Replacement `dispatch.json` snapshots receive the same owner before atomic publication;
a failed transfer preserves the previous snapshot. No existing receipt is swept or migrated.

The existing receipt root is never chowned by this setting. Deployment must provision the
shared directory with mode 0700 and the intended reader owner, accessible to both processes.
The writer needs permission to perform the configured transfer and continue updating files.
Shared mounts and live configuration remain operator-owned deployment work.

## Read-only evaluator catalog preflight (#321)

After selecting a clean reviewed Harness checkout, run:

```sh
"$PRIVATE/divybot" matrix evaluator-preflight \
  -source "$HARNESS_CHECKOUT" \
  -revision "$HARNESS_COMMIT" \
  -request "$PRIVATE/evaluator-request.json" \
  -opencode "$OPENCODE_BINARY"
```

The request contains `tier`, an evaluation `role`, and `generatorModel` (the logical model
already selected for the author). It can include existing `authorization` for a privileged
tier and explicit `unavailableTransports`. It cannot supply a concrete evaluator ID, worktree,
session, credentials or an owner override. Model IDs, family checks, cells and provider order
come from the pinned Harness configuration document; no daemon model list is introduced.
The pinned source adapter remains interim under [Harness #270](https://github.com/rickylabs/harness/issues/270).

This command checks the source pin and clean state before and after importing Harness's
read-only OpenCode preflight. `-opencode` is the host's OpenCode 2.x CLI, as in `opencode.binary`
(absolute or `$HOME/`-relative); without it the command refuses with `opencode-binary-unconfigured`.
It invokes only that executable, `api --standalone model.list` over an in-memory database (Harness
68f804a or later), with the upstream output bound and deadline. It never starts a turn, contacts a dispatch host,
changes configuration, reserves a receipt, polls issues or posts to GitHub. The request is
bounded to 64 KiB and unknown/duplicate JSON fields are refused.

Exit 0 reports catalog membership for the selected exact provider/model ID. A missing ID
returns exit 2 with `launcher-model-absent`, the exact selected model and launcher. An
unavailable catalog is also named; generic invalid-input/source failures expose fixed codes.
No source path, authorization rationale, session reference or native exception is projected.

Every catalog result also reports `dispatchStatus: inconclusive` and
`dispatchReasonCode: observer-unavailable`. Catalog membership is not successful reachability,
quota, effort support or independent observed identity. The normal evaluator-dispatch guard
stays in force. Applying a reviewed source pin to private live configuration remains an
operator action; this PR changes neither the daemon's native transport admission nor that
configuration.
