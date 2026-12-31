# Offline dependency receipt check

This opt-in check covers **one npm lockfile** at two commits. At the initial
revision, frontend CI checks lockfile consistency with an npm dry run, and
Gitleaks checks secrets. Neither provides full dependency scan coverage.
This script consumes existing CycloneDX and Grype JSON without running a
scanner, installing packages, or changing the PR acceptance workflow.

```sh
node --test scripts/dependency-receipt.test.mjs
node scripts/dependency-receipt.mjs "$BASE_SHA" "$HEAD_SHA" receipt.json \
  base.cdx.json head.cdx.json base.grype.json head.grype.json
```

Supply current full lowercase commit IDs from the PR independently of the
receipt. Run the validator from trusted code. Use a trusted producer for
the receipt and artifacts. File hashes detect changed evidence, but anyone
able to replace the receipt can also replace those hashes. Never accept a
receipt supplied by the candidate branch as proof.

The receipt JSON contains `base` and `head` objects, each shaped like this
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
