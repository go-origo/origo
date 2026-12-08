# Security policy

## Supported versions

We review security reports against `main` and the latest stable release of each Origo module, if available. Fixes land on `main` first. The advisory will list affected versions and describe how to upgrade or work around the issue.

## Report a vulnerability

Use [GitHub's private vulnerability report form](https://github.com/go-origo/origo/security/advisories/new) when it is available. If you can't open the form, contact an Origo maintainer privately. You can also open a GitHub issue asking for a private reporting channel. Keep the vulnerability details out of that issue.

Include the affected module (`github.com/go-origo/origo` or `github.com/go-origo/origo/grpc`), its version or commit SHA, and the Go version. Tell us which transport and configuration are involved, what you observed, and what an affected application could expose or allow. A small example using test data helps us confirm the issue. Remove credentials, tokens, and personal data from anything you share.

## What happens next

We'll review the report privately and may ask for more details. If we confirm the issue, we'll coordinate a fix and disclosure with you through [GitHub Security Advisories](https://github.com/go-origo/origo/security/advisories). Please keep the details private while we work on the fix.
