# Changelog

## v0.29.0 — 2026-12-31

- IPAM separates allocatable capacity, reservations, active leases and occupied pool addresses. Search by address, hostname, MAC or lease ID, choose an address space and inspect ownership at a point in time. Live permissions apply to search, evidence and export.
- DHCPv4 can turn a verified active lease into a reservation on the local authoritative SQLite store. The lease remains active. A and PTR changes are previews. Low-capacity events track sustained shortages and observed recovery.
- The dashboard links directly to addresses, leases and recent queries. DNS and DHCP logs retain filters. The console loads UI components on demand and keeps the subnet wizard usable on narrow screens.
- DNS enforces zone view bindings for client networks and reports authoritative signing separately from recursive validation. Fixes include live WAL pool refresh, atomic subnet prefill, lifecycle filters and draining DNS logs once during shutdown.
- Review draft impact and branch subnet plans, check and replay mapped CSV imports, reconcile site inventory, examine snapshot coverage and run isolated restore drills. Optional OIDC maps explicitly linked identities to allowed local roles. Local sign-in remains the default.
- IPv6 prefix planning and experimental address and prefix delegation include visibility into client bindings. DHCPv6 relay, dynamic DNS and HA interoperability still require separate validation.

**Upgrade.** Back up the complete deployment before upgrading. Control migrations 070–075 and data-plane migrations 030–033 run on startup. A configuration snapshot alone does not contain active leases, host keys or all runtime state. Restore a matching pre-upgrade backup when reverting to v0.28.0.

**Deployment limits.** Branch plans are read-only. Host operations and external notification delivery require a trusted service or receiver. Single-host container tests do not certify physical quorum, fencing or hardware durability.

## v0.28.0 — 2026-12-27

- DHCP and IPAM retry recoverable SQLite projection errors without a process restart. Regression drills cover blocked writes, lease continuity and backlog recovery.
- Cluster coordination retains follower heartbeats and checks writer epochs during partitions. V2 diagnostics report local HA state.
- V2 adds 14 guarded operations, including signed licence renewal, passive IPAM inventory and pending fence evidence. Renewal requires a restart to apply.
- The dashboard and navigation expose DHCP and IPAM workflows. Control database migration 069 stores request reservations, challenges and evidence. Back up data before upgrading.

**Site acceptance still required.** Pairing, takeover, recovery, backup restore, upgrade and notification delivery require an independently trusted host service, which is disabled by default and not included. See docs/CONFIG-REFERENCE.md. No live host execution, 72/168-hour soak, physical hardware fault or cross-host quorum validation is claimed.

## v0.27.1 — 2026-12-12

Defect fixes found by running the product rather than by reading it. Each was
reproduced before it was fixed, and each fix carries a regression test that was
verified in the failing direction.

- dns(configver): `transfer_policy` was validated as JSON while its only reader parses `addr|tsig-name|tsig-secret|algo`, so every real secondary zone was rejected at publish time. Validation now matches the reader, and only for secondary/stub zones where the column is consumed.
- dns(transfer): a manual secondary sync built its client from the control-plane database while the DNS plane reads the data-plane one, so transferred records landed where nothing looks; and the store was never republished after a transfer. Both fixed, verified against a live Knot DNS master with TSIG.
- dns(dnssec): the validator existed with tests but no production caller, so forwarding never reached a verdict. It is now wired into the recursion path and the prefetch path, and refuses to cache a bogus answer.
- dns(dnssec): signature selection matched by type alone, which let a signed record appear to vouch for an unsigned one at a different name. Matching is now by owner name and type.
- dns(dnssec): trust anchors gained a config entry (`dns.dnssec.trust_anchors`, `zone|keytag|algorithm|base64key`), parsed strictly at startup. The tag check accepts either key role, because the same material hashes differently as a KSK and a ZSK and a deployed zone signs with the ZSK.
- dhcp(ha): auto-failover's documented priority tie-break was never implemented — `Priority` reached only a log line — so a symmetric partition could promote both standbys. The priority now travels in the handshake and gates promotion, verified on a two-container pair in both directions.
- scripts: added a soak harness that fails on a short window, a sample gap, an unexpected restart, an invariant violation, or any unhealthy sample.

Verification state for this candidate: local evidence 649 PASS_LOCAL / 185 blocked of 834 (PARTIAL_OK, GATE_VERIFY_OK); typecheck, lint, build, e2e and 40 browser suites green; go test clean. The blocked remainder needs dual-machine hardware, a real Linux host, completed 72/168-hour soak windows, or third-party signature review and legal approval, none of which this lab can supply. LOCAL_COMPLETE is not reached.


## v0.27.0 — 2026-12-11

- Console UI/UX hardening from human-driven browser passes (real Chromium/WebKit, zh-CN + en-US, four layouts). Navigation: DHCP → HA Status and IPAM → Retirement Archive now render real TDesign icons (their previous symbols do not exist in the vendored icon set and drew nothing), the top-menu layout gained the missing icon slot for all 36 entries, and collapsed-sidebar group triggers are real buttons with localized accessible names (previously unnamed images to screen readers) that open on Enter/Space.
- Dashboard: the DNS stats chart is a purpose-built SVG component (round y-ticks, smooth area/line for total vs cached, hover guide with a value tooltip, designed empty state) replacing the sparse-data ECharts rendering; the output-overview right rail gained styled stat tiles and a divider-separated response-code breakdown (its classes previously had no stylesheet at all); the first KPI card no longer uses a solid brand block and the four cards align edge-to-edge with the chart card.
- Accessibility and consistency guards from the earlier round remain green: 576/576 navigation icons drawn across engines/layouts/locales (independent re-verification), 24/24 collapsed triggers with accessible names, keyboard navigation 4/4, contrast findings closed via the TDesign token bridge.
- Gates for this release: make verify = verify: OK, 40 browser suites TOTAL_FAILS=0, e2e exit 0, route-audit/keyboard/theme/contracts/docs/i18n guards 0. Full evidence in docs/audit/IMPLEMENTATION-STATUS.md (§1bp–§1bq) and the per-task artifacts.



## v0.26.0 — 2026-12-10

- Console gains four contract pages: the job centre (/settings/jobs, reading the real v2 jobs surface with lifecycle and commit state in separate columns), global associated search in the header (menu hits plus real IPAM data, each labelled by source, navigating to /ipam/addresses), resolver settings (/dns/resolver, read-only, stating that no resolver ACL is persisted) and cluster operations (/cluster, read-only solo facts with the inventory endpoints declared unavailable).
- The console now claims 38 TDesign pages and the browser regression 40 suites (TOTAL_FAILS=0). typecheck, lint and build are green.
- The associated search surfaced a real defect: the v1 IPAM list endpoint filters by exact ip only, so the search narrows an IP-shaped query to the subnet whose CIDR contains it and pages inside that, instead of claiming a server-side text search.
- Evidence baseline for this candidate: PASS_LOCAL 630 / BLOCKED 204 of 834 (PARTIAL_OK, GATE_VERIFY_OK). The blocked remainder needs dual-machine hardware, a real Linux host path, 72/168-hour soak windows, third-party signature review, legal approval and an independent reviewer, none of which the macOS + OrbStack lab can produce; every item is recorded in docs/audit/IMPLEMENTATION-STATUS.md with its code-level reason rather than a blanket skip.
- Verified locally in real Linux environments: cross-built arm64 and amd64 ELF candidates run in alpine containers (health, authenticated API calls), the shipped systemd unit starts, restarts and recovers from SIGKILL on an OrbStack Ubuntu guest (systemd 255) as a dedicated goddi user, and DoT/DoH/DoQ were exercised with independent clients showing both the success and the certificate-refusal path.
- Known limitation recorded rather than hidden: OrbStack's container drop-in resets the unit's NoNewPrivileges/ProtectSystem/ProtectHome/PrivateTmp, so unit hardening is NOT in effect on that host.

## v0.25.4 — 2026-12-02

- test(release): `TestTheCIBuildVersionMatchesTheBinary` pins the `-X main.Version` build flag and the `release_smoke.sh` expected version in `.github/workflows/ci.yml` to `main.Version`, so a release can no longer leave CI exercising a different version than the binary reports (PR #10).
- Aligns the release tag with `main`; no runtime behaviour change from v0.25.3.

## v0.25.3 — 2026-11-27

- test(dhcp/ha): stabilise `TestATakeoverIsRefusedWhileThePrimaryStillAnswers` under `-race`. It only waited for the primary to see its mirror; on a loaded runner the standby could still be a heartbeat behind and the takeover ran against the "never heard from the peer" state, which is correctly permitted. The test now waits until the standby has persisted `ha_peer_seq_at` before asserting the refusal. Production logic is unchanged (Issue #8, PR #9).
- Release housekeeping only; the shipped binaries behave the same as v0.25.2.

## v0.25.2 — 2026-11-27

- Console navigation is task-first: top-level groups reduced from 8 to 7 (Tools folded into Logs and Diagnostics, Administration renamed Identity and Access, the duplicate System Settings child renamed General Settings, Debug Client renamed DNS Query Tool). All 30 entries, URLs and read/write permissions are unchanged.
- Header quick search now uses the same permission-filtered navigation tree as the sidebar, so a restricted user can no longer search up to a page they cannot open.
- Breadcrumbs and menu expansion resolve the parent group from the navigation tree, including groups that span several URL namespaces; group titles are native buttons and expand from the keyboard.
- Fix empty layout groups left behind after permission filtering (they produced "Error transforming route" for restricted roles).
- Render configuration-version history timestamps through the shared API-time formatter instead of raw ISO strings.

## v0.25.1 — 2026-11-20

- Clear the CI gate debt that surfaced after v0.25.0. The branch had accumulated 51 un-pushed commits that never ran CI; this release makes all five CI jobs pass.
- lint: fix 33 golangci-lint findings (ineffassign 5, staticcheck 21, unused 7). Deliberate nil-context negative tests are annotated with a justified nolint rather than changed.
- security (Go): bump the toolchain to 1.26.11 (standard-library fixes in 1.26.9-1.26.11) and golang.org/x/net to v0.60.0; govulncheck is now clean.
- security (frontend): upgrade axios, vite, vue-i18n, qs and oxfmt, and pin transitive packages (follow-redirects, source-map-js, tinypool, @vue/server-renderer, @intlify/*, braces, decode-uri-component, esbuild, glob, micromatch, minimatch, postcss) via pnpm overrides. pnpm audit reports no known vulnerabilities and the frontend still builds.
- Note: the v0.25.0 tag was published with red CI; its binaries were fine, but this release supersedes it as the first green-CI release of the TDesign console.

## v0.25.0 — 2026-11-20

- Rebuild the admin console on the TDesign Vue Next Starter theme, replacing the
  Naive UI frontend. All 32 console pages, the API surface and the DNS, DHCP
  and IPAM flows remain usable.
- Align the console with the upstream starter layout: 56px header, 64px
  collapsed sider, #0052D9 brand, 6px radius and an 11-section settings drawer,
  with light and dark themes driven from one token source.
- Fix dialog sizing so modals stay inside the viewport at every screen size; the
  previous fix only covered mobile and left the confirm button off-screen on
  desktop.
- Make delete confirmations render a readable subject instead of an empty body
  and an opaque UUID.
- Resolve zone-type and revision-note enums through the locale tables instead of
  printing raw backend tokens.
- Validate zone names as domains before they reach the API.
- Render the configured watermark (it was never displayed) behind a drawer switch.
- Remove four frontend modules with no importer (useEcharts, useCaptcha, the
  unused REG_* constants and isPC).
- Stop tracking web/dist (regenerated by `make web-build` and the Dockerfile)
  and fix the image build: exclude web-admin/node_modules, allow overriding
  GOPROXY and cache Go modules, so a workstation build no longer hangs.
- Keep the existing production and deployment boundaries unchanged.

## v0.24.1 — 2026-09-24

- Update the Docker runtime image from the unsupported Alpine 3.19 branch to the supported Alpine 3.24 branch.
- Pin pnpm to the version used by the build and release workflows.
- Keep Makefile-built binaries aligned with the source release version before a tag exists.
- Build and run the production container in CI; smoke test both Linux architectures on their native runners and smoke test the release binary before publishing it.
- Keep the existing v0.24.0 security and quality improvements and documented deployment boundaries.

## v0.24.0 — 2026-09-24

- Harden frontend dependencies and remove known vulnerable dependency paths.
- Improve frontend API behavior, validation, and lint cleanliness.
- Update release metadata and document feature and deployment validation boundaries.
