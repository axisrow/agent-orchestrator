# Offline dependency receipt check

This opt-in check covers **one npm lockfile** at two commits. At the initial
revision, frontend CI checks lockfile consistency with an npm dry run, and
Gitleaks checks secrets. Neither provides full dependency scan coverage.
This script consumes existing CycloneDX and Grype JSON without running a
scanner, installing packages, or changing the PR acceptance workflow.

```sh
node --test scripts/dependency-receipt.test.mjs
node scripts/dependency-receipt.mjs "$BASE_SHA" "$HEAD_SHA" \
  "$REPOSITORY" "$WORKFLOW_PATH" "$LOCKFILE_PATH" \
  "$TRUSTED_ROOT" receipt.jsonl receipt.json \
  base.cdx.json head.cdx.json base.grype.json head.grype.json
```

## Producer verification

**Workflow enforcement remains on hold.** No producer workflow or required
check is installed by this change. Unsigned receipts return UNKNOWN.

Run trusted validator code with a trusted GitHub CLI on PATH. Supply current
full lowercase PR commit IDs independently. Set the expected repository
(`owner/repo`), reviewed producer path (e.g. `.github/workflows/dependencies.yml`),
lockfile path (e.g. `scripts/package-lock.json`) and GitHub attestation trust
root file from protected policy. Never load policy, executables or trust
roots from the candidate. Keep trust roots current. Offline verification
cannot detect repository name reuse after signing.

The CLI calls [gh attestation verify](https://cli.github.com/manual/gh_attestation_verify)
with a local bundle and custom trusted root. It requires SLSA v1 provenance
from a GitHub-hosted runner, the exact workflow certificate identity on
`refs/heads/main`, and both source and signer digests equal to the PR base
commit. This narrow policy assumes a direct workflow on main. Reusable
signers and PR merge refs are unsupported. A failed or unavailable verifier
blocks the check.

The producer signs **one comparison receipt** as the sole subject. The
validator checks its exact SHA-256 against the verified statement before
parsing those bytes. The signed receipt binds both commit IDs to their
respective graph and report digests. The head is data inspected by the
trusted base workflow. It must never provide executable producer code.

## Receipt format

The receipt JSON contains a top-level `lockfile` matching the expected path
and `base` and `head` objects, each shaped like this
illustrative record (replace placeholders with actual values).

```json
{
  "sha": "<full commit SHA>",
  "scope": "npm-lockfile",
  "complete": true,
  "sbomSha256": "<lowercase SHA-256 of exact CycloneDX bytes>",
  "reportSha256": "<lowercase SHA-256 of exact Grype bytes>",
  "coveredPurls": ["pkg:npm/example@1.2.3"]
}
```

The producer must verify the same lockfile path at each revision, complete
resolution, identical scanner settings and advisory snapshot, successful
unfiltered scans of those SBOMs and actual scanned package inventories.
Leave `complete` false if any of that is uncertain. Grype matches alone
cannot establish `coveredPurls`. Copying the expected list from the SBOM
would defeat the coverage check. An omitted subtree absent from both
artifacts cannot be detected independently here.

- For the graph shape see `npm sbom --offline --ignore-scripts --package-lock-only --sbom-format=cyclonedx`.
  Each non-root component needs a unique versioned npm PURL. Include
  explicit dependency lists for every ref, even leaves. The validator
  reports a shortest path from a direct dependency, breaking ties by ref.
- Grype JSON needs UTC `descriptor.timestamp`, scanner version, valid DB
  status with UTC `built`, and `matches`. Both scans must use the same
  version and DB build time. The DB may be at most 24 hours old at
  validation and cannot postdate its scan. Ignored matches, package alerts,
  missing severity or unmapped findings invalidate the comparison.
- A finding is keyed by resolved PURL and advisory ID. A version change
  retires the old key and any still-affected new version counts as introduced.
  `fixed` means the old key disappeared. Review paths and advisory details
  before inferring remediation.

The single JSON verdict is `PASS` (exit 0) for complete evidence with only
unchanged, reduced or fixed findings, `FAIL` (1) for any introduced or
worsened finding, or `UNKNOWN` (2) for insufficient evidence. Only exit 0
satisfies this check. It cannot certify absence of vulnerabilities or cover
Actions, deployed bundles, other lockfiles or runtime provenance. Those
require independent evidence and remain unknown here.
