# 0019 — Public Catalog Website: Server-Rendered, Independent of Anonymous Reads (2026-12-14)

## Status

Accepted (implemented on `feat/mirror-orchestration-20261214`; the six document
endpoints are registered in MC-Contract `docs/api/openapi/ha-cupbearer.yaml`)

## Context

Spec §3 asks for a browsable catalog site on every distribution node. Three
things the spec does not settle, and each one is a decision a later reader must
not silently re-litigate: who renders the HTML, whether publishing the site also
publishes the bytes, and how the site tells apart "not public here", "nothing to
show", and "this version does not exist".

## Decision

**The node renders the pages itself; there is no generator, no SPA, no
client-side fetch.** `internal/distribution/website/router.go::Mount` registers
the six paths on the distribution listener's own gin engine
(`internal/distribution/server/router.go` calls `internal/distribution/server/website.go::mountWebsite`),
and the data comes from the same verified state the API serves
(`internal/distribution/server/website.go::CatalogSnapshot`). The reference shape
is GitHub Releases — project list → version table → release detail carrying the
canonical artifact links, the revocation banner and the grace deadline — because
that shape already answers, in order, "does this exist, where do I get it, and
why should I not trust it". A prebuilt static site would have to re-derive the
verified catalog on a schedule and would go stale exactly where it matters
(yanked/graced versions), which is what §5.3 forbids.

**`website.enabled` and `node.public` are orthogonal.** The switch decides only
whether the paths exist; whether an anonymous visitor can pull bytes is decided
by `node.public`, recorded as `AnonymousReads` (`internal/distribution/server/website.go:L41-L53`).
So a private node may publish its catalog and must not hand out downloads: rows
render `本节点（取件需凭据）` with no `href`, the page states that anonymous
fetching is not open (`internal/distribution/website/router.go:L212` and
`internal/distribution/website/router.go:L220`), and
the claim is verified rather than asserted — `internal/distribution/server/website_test.go::TestWebsitePrivateNodeGivesNoAnonymousLinks`
requests the canonical artifact path anonymously and requires a non-200 from
`internal/distribution/server/handlers_read.go::handleCanonical`.

**Site off is indistinguishable from "no such page".** Every path answers 404
with `X-Error-Code: catalog_website_not_exposed` and a plain HTML body that
mentions no project, nothing else (`internal/distribution/website/router.go::notExposed`).
No redirect to a login, no "enable the site" hint: the switch state is not
public information.

**Exposure mode filters listing only; it never changes readability.** `full |
upstream | limited` is applied while building the snapshot
(`internal/distribution/server/website.go::websiteAllows`), so a hidden project
is absent from the index. Direct paths to it answer `catalog_project_not_found`,
not 403 (`internal/distribution/website/router.go:L134`) — a 403 would
confirm that the project exists, which is the fact the mode is meant to hide.

**Three states stay three different answers.** Catalog unreadable → 503
`catalog_index_unavailable` (`internal/distribution/website/router.go::unavailable`);
exposed-but-empty → 200 with an empty table; unknown version → 404
`catalog_release_not_found` (`internal/distribution/website/router.go::release`).
Collapsing the second into the third is what makes an operator think a sync
failed when the filter is simply empty.

**Withdrawal is a label, not an erasure.** Yanked versions are excluded from the
browse lists and counted in the project-page note instead, while the detail page
remains reachable and is marked revoked with its reason; a grace period shows
`remove_at` in both the listing flag and the detail banner
(`internal/distribution/website/router.go::versionRow`,
`internal/distribution/website/router.go:L381-L390`). Downloads of a revoked
version keep working — revocation removes trust, not availability.

**The published origin comes from the request, not from config.**
`internal/distribution/server/website.go::requestBase` derives
`scheme://Host` (honouring `X-Forwarded-Proto`), because the node does not know
the domain its operator put in front of it; a configured origin would mint links
that break under any other hostname.

## Consequences

- The six endpoints are registered root-relative in the contract and mounted
  under `website.base_path`, default `/_mirror`
  (`internal/distribution/config/config.go:L93-L94`), so the drift check needs
  routes extracted from `internal/distribution/website/router.go` in addition to
  the API router.
- Site pages are **not** envelope responses: status code + `X-Error-Code` +
  `text/html`. The `catalog_*` codes are written as literals in the website
  package rather than collected in `internal/distribution/mirror/codes.go`, so a
  consumer that derives the code list from one file alone will miss them.
- Cache headers are bounded (`internal/distribution/website/render.go::cacheBound`
  feeds the `Cache-Control` header, default 30s) and the same
  bound is printed on the status page, so an operator reading the page can see
  how long a revoked list may survive upstream.
- Writing these tests found a live defect: the status template referenced a field
  the view struct did not have, so `/_mirror/status` answered 500. `html/template`
  checks nothing at compile time, therefore every new page field must arrive with
  a page test that actually requests the route.
