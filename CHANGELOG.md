# Changelog

Releases are tagged on GitHub; each rc is a pre-release with the pull
requests it carries. This file is the story per release.

## 0.6.0-rc3 — 2026-12-31

Reverse-proxy reconnect recovery, post-install GPU setup guidance, richer
unused-volume cleanup details, fail-closed compose validation, and demo
startup fixes.

- **Reconnect disconnected reverse proxies from Settings.** Allow
  **Settings > Names** and `POST /api/names/link` to reconnect both
  locally installed and hand-linked reverse proxies after a key rotation
  or revocation. Local proxy reconnects redeem directly against the local
  container endpoint and store a stack-scoped key override to preserve
  container-only trusted proxy rules and subnet `proxySources`, while
  hand-linked proxies reconnect in place without tearing down self-HTTPS.
  (#497)
- **Reversible name-suggestion dismissal.** Dismissing unnamed-app
  suggestions now offers an Undo toast and a reachable control to review
  and add previously hidden apps later. (#496)
- **Dismissible Finish GPU setup banner.** New installs with host GPU
  passthrough enabled show a lowest-priority, daemon-tracked setup card
  with a one-click render-node path copy chip and dismiss button without
  nagging upgraded stacks. (#492)
- **Unused volume details in System > Cleanup.** Show each unused Podman
  volume's origin (anonymous vs. project), size, age, and top entries
  under a bounded inspection budget, with a calm **All empty** summary
  when all unused volumes are empty anonymous volumes. (#494, #495)
- **Corrupt compose fail-closed and UI polish.** Refuse to bring up a
  stack with malformed `compose.yaml` instead of falling back silently,
  surface the YAML error on the stack page, and fix mobile badge wrapping
  and French middot spacing. (#495)
- **Live demo startup fix and CI smoke test.** Resolve `auth` fetch
  lazily so the static browser demo boots cleanly, and run a hardened
  headless Chrome smoke check against the built demo in CI. (#491, #493)

## 0.6.0-rc2 — 2026-12-28

Catalog and manifest pre-flight hardening and UI dependency updates.

- **Fail-closed `x-fjord.requires` and manifest version checks.** Verify
  real host DRM render nodes and engine GPU support for `requires: [gpu]`,
  refuse `requires: [gpu-cuda]` where CUDA passthrough is unavailable,
  reject unrecognized future requirement tokens instead of ignoring them,
  and decode and enforce manifest-level `x-fjord.min_catalog_version` on
  both `/api/apps/<id>/plan` and direct `/api/apps/install` requests.
  (#489)
- **Schema and CLI/TUI parity.** Sync `fjord-compose-v1.json` with active
  v1 variable fields (`format: password`, `needs: domain`, `behind_proxy`),
  keep `hardware` and `hardware.gpu` extensible for additive v1 fields, and
  decode `variables[].level` in `manifest.Parse` so CLI and TUI grouping
  matches the web UI. (#489)
- **UI dependency updates.** Updated `svelte` (5.63.0), `vite` (8.4.6),
  `@sveltejs/vite-plugin-svelte` (7.4.0), `svelte-check` (4.8.2), and
  `js-yaml` (5.6.1). (#488)

## 0.6.0-rc1 — 2026-12-27

Persistent OS jails and containers across Podman and AppJail, opt-in
Linux containers on FreeBSD via Linuxulator, host GPU render-node
passthrough, self-HTTPS publishing, opt-in step-up password checks,
daemon-owned persistent shells, a unified Create your own workspace, and
custom stack icons with colored monogram fallbacks.

### Persistent OS jails & containers

- **First-class persistent OS jails and containers.** Create long-lived
  OS jails and containers whose writable root filesystem survives Stop,
  Start, Restart, and network or mount edits across both Podman and
  AppJail (including OCI base images on either engine and official
  FreeBSD `base.txz` thin and thick releases on AppJail). (#454, #458,
  #478)
- **In-place packages, services, and rootfs visibility.** Manage
  packages and daemons inside running jails across FreeBSD `pkg`/`rcd`/
  `rc.d` and Linux `apt`/`apk`/`dnf`/`microdnf`/`pacman`/`zypper`/
  `xbps`, view rootfs disk usage with ZFS dataset integration and restore
  points across rootfs and companion app-data datasets, and enable
  opt-in scheduled package upgrades. Guest helpers protect `FreeBSD-*`
  pkgbase packages from removal, prefer `rcctl` over `rc.d`, run a boot
  pass for enabled services, and return clear errors when systemd is not
  PID 1. (#454, #458, #476, #478)
- **OS base image catalogs and UFS setup flow.** Split **Settings >
  Catalogs** into separate **App catalogs** and **Base image catalogs**
  sections with seeded FreeBSD and Linux base presets, ranked version
  tags, and non-blocking remote release checks. On UFS hosts, Setup now
  runs the Storage step before Host setup with a plain-English `vfs`
  explanation and switches Podman from `zfs` to `vfs` before starting
  the API service. (#452, #453, #458, #481)

### Linux containers on FreeBSD & prerequisites

- **Opt-in Linux containers via Linuxulator.** Enable **Allow Linux
  containers** in **Settings** to surface Linux apps in the App Store and
  sync Linux base image catalogs on FreeBSD Podman hosts, injecting
  `platform: linux/<arch>`, validating `linux/<arch>` tags during
  image pulls and updates, and marking Linux apps with a Linuxulator
  badge. (#444, #452, #453, #480)
- **App prerequisite gates (`x-fjord.requires`).** Added an optional
  `linuxulator` check in **System > Checks** (checking `linux64`/`linux`
  kernel modules, `linprocfs`, `linsysfs`, `fdescfs`, `tmpfs`, and
  `vfs.inotify.max_user_instances` with a one-click enable action) and
  `x-fjord.requires` enforcement across the install plan API, Install
  Wizard, CLI, and TUI. (#442, #480)

### Hardware GPU passthrough

- **Opt-in host GPU render-node passthrough.** Stacks using
  `x-fjord.hardware.gpu` automatically detect DRM render nodes
  (`/dev/dri/renderD*` and backing `/dev/drm/<N>` on FreeBSD, filtering
  out virtual GPUs) in an optional `gpu-dri` check, default GPU access
  on when hardware is present for optional-GPU apps, and toggle cleanly
  between GPU and CPU in the Install Wizard, CLI/TUI, and **Stack >
  Settings**. On FreeBSD, Podman passes render nodes via OCI CDI
  (`/var/run/cdi/fjord-gpu.json`, exposing only `/dev/dri/renderD*` and
  mode `0660` backing `/dev/drm/<N>` without editing `/etc/devfs.rules`)
  and AppJail uses per-jail devfs rules, injecting `VIDEO_GID`
  automatically and syncing on startup, install, Day-2 toggle, start,
  restart, and update. Upgraded `v0.5.1` stacks backfill Day-2 GPU
  toggles from their original manifests. (#466, #470, #471, #472, #480,
  #482)

### Security, self-HTTPS & step-up checks

- **Self-HTTPS publishing.** Publish fjord itself over HTTPS through a
  linked reverse proxy with dynamic host allowlisting, automatic proxy
  container and LAN IP tracking, and an automatic 60-second revert to
  HTTP if TLS verification fails (plus `fjord allow-http` recovery).
  Reverse-proxy `Origin` checks and trusted proxy lists now handle
  external and container proxies cleanly. (#460, #479)
- **Opt-in step-up password checks and exec audit history.** Added a
  **Settings > Account** option to require password re-confirmation
  hourly before opening shells, adding host-level capabilities or
  non-managed mounts, toggling GPU passthrough, or turning step-up
  checks off, backed by one unified Compose and AppJail capability
  scanner across the server and CLI. Shell sessions are recorded in
  **History** regardless of the step-up setting. (#461, #473, #481)
- **Path, mount, SVG, and session hardening.** Scoped jail DNS and
  owned-directory provisioning to `os.OpenRoot` handles, rejected symlink
  escapes on jail mounts and `MkdirOwned`, tightened stack name and
  browse path validation, blocked SMIL/CSS XSS vectors in uploaded SVGs,
  set `Secure` on logout cookies over TLS, and added global sign-in
  rate-limit ceilings. (#438, #457, #459, #473, #479)

### Persistent shells

- **Daemon-owned persistent terminal sessions.** Interactive **Shell**
  drawer sessions stay alive in `fjordd` across tab switches, page
  navigation, and browser reloads, replaying a UTF-8-safe 256 KiB
  scrollback ring while stripping terminal inquiry escape sequences so
  cursor-position replies never echo to the prompt. Up to four
  concurrent shells are supported per container, idle detached shells
  reap after four hours, and open shells tear down cleanly on Stop,
  Restart, Update, Restore, Delete, logout, and daemon shutdown. (#450,
  #451, #478)

### Icons, interface & catalog

- **Unified Create your own workspace and Start after creating.**
  Combined custom Compose stacks and persistent jails/containers into a
  single **Create your own** view with friendly generated draft names, a
  pre-install icon picker, and a **Start after creating** toggle shared
  with **Install from store**. (#474, #475)
- **Custom stack icons and 2-letter monograms.** Choose icons from
  catalogs, offline OS marks, a browsable embedded dashboard-icons
  index (with category filter tabs, stack-aware suggestions, curated
  previews, and paginated browsing), or validated SVG/PNG uploads, with
  automatic 2-letter colored monogram tiles when no icon is configured
  or an image fails to load. (#459, #469, #470, #471, #472, #481, #486)
- **Complexity-checked password secrets and version picker polish.**
  Added `format: password` secret generation (20-character mixed-case,
  digit, and safe symbol passwords) for apps whose startup login checks
  reject pure-hex secrets, deduplicated the Install Wizard version
  summary, and filtered out mismatched higher-semver pins on explicit
  `major.minor` version trains. (#483, #485)
- **Catalog, Settings, contrast, and mobile UX polish.** Reorganized
  **Settings** around a default **General** tab, moved the theme toggle
  and shortcuts trigger to the sidebar footer, normalized cross-catalog
  categories and app IDs in merged catalog views, enforced
  `min_catalog_version`, matched descriptions in App Store search,
  sorted sidebar stacks by display label, resolved WCAG AA contrast and
  390px/375px mobile layout issues, added plain-HTTP clipboard copy
  fallbacks, and completed French translations across new views and
  helpers. (#443, #445, #446, #462, #475, #481)

### Storage, networking & cleanup

- **Safe cleanup, dataset scoping, and rollback.** Redesigned
  **System > Cleanup** around unified checklist cards with inline
  reclaimable item previews, a segmented engine switcher, Podman
  orphaned compose network and build-container detection, and
  `Unused networks` unchecked by default. Removed destructive
  `podman system prune --build` and unfiltered `podman network prune`
  fallbacks, protected AppJail roots and active host mounts in
  **System > Cleanup**, surfaced cleanup errors and multi-delete
  feedback, avoided caching failed disk-usage probes, scoped ZFS
  property/kept-copy queries, and guided fresh ZFS hosts toward a
  dedicated App data dataset. (#447, #448, #449, #453, #463, #476, #484)
- **LAN IP collision probing and stopped-stack IP warnings.** Probed
  FreeBSD LAN bridges via BPF ARP before pinning pool addresses,
  re-probed reverse-proxy TLS targets when LAN IPs or bridge ports
  change, warned instead of hard-blocking when saving a static IP used
  by a stopped stack, and surfaced real 409 conflict details instead of
  generic stale-compose notices. (#455, #456, #477, #479)

### Fixes, hardening & CI

- Fixed `fdescfs` fstab preview duplication, `appDataZFS` lazy probing,
  and Linuxulator check hints in **System > Checks**. (#464, #468,
  #480)
- Updated `stack.Manager.List` to skip invalid legacy directories so
  engine migration never aborts, fixed `BottomDrawer` mobile docking
  and `App.svelte` dirty-state preservation on save, and added modal
  `Escape` and focus handling. (#475, #480, #481)
- Prepended matching `CHANGELOG.md` sections to GitHub release notes,
  updated Playwright UI suites, and bumped `golang.org/x/crypto`,
  `vmactions/freebsd-vm`, and UI dependencies. (#437, #439, #440, #441,
  #465, #467, #481)

## 0.5.1 — 2026-12-18

Interactive `fjord install` TUI and 0.5.0 CLI parity, unified banners,
in-place adoption of existing ZFS datasets, native FreeBSD netavark
`dhcp-proxy` and bridge VLANs, published ports overview, install wizard
setup notes, faster ZFS and AppJail status queries, and catalog
directory support.

- **Unified global and inline banners.** Replaced stacked job,
  condition, and notice banners with a single prioritized global banner
  slot and consistent inline banner behavior across **Dashboard**,
  **System**, **Settings**, and stack pages. (#435)
- **Adopt existing ZFS datasets in place.** When an adopted stack's app
  data folder is already mounted from its own ZFS dataset, fjord now
  detects it and offers **Use dataset** to tag it and save an initial
  restore point without stopping the app or copying data. Same-location
  migrations also check for colliding unmounted datasets before moving
  data. (#434)
- **Native FreeBSD netavark `dhcp-proxy` and bridge VLANs.** Podman
  networking on FreeBSD now supports native netavark `dhcp-proxy` and
  bridge VLANs. (#431)
- **AppJail OCI shells and Settings tab bar fix.** Switched OCI jail
  shells to `appjail oci exec` (#432) and prevented a vertical scrollbar
  on the **Settings** tab bar (#429).
- **Interactive `fjord install` TUI and CLI parity.** Running
  `fjord install <app>` on a terminal now opens a three-level
  configurator matching the web wizard, while `--plan [--json]` and
  full install flags (`--path`, `--service-net`, `--restart`,
  `--auto-update`, `--fresh-data`, `--no-start`,
  `--allow-capabilities`, `-y`) keep scripts and non-TTY installs
  deterministic. Added `fjord history`, `fjord checks [--fix]`,
  `fjord snapshot`, and offline `fjord validate <file>`. (#423)
- **Clickable job banner rows.** Active job banner rows now link
  directly to the stack page, **Output**, and **Logs**. (#426)
- **Published ports summary tab.** **Networks** now includes a
  **Published ports** tab showing every host-published port across
  running and stopped stacks, with filtering by interface binding,
  stack grouping, and port sorting. (#409)
- **Setup notes in the install wizard.** Catalog manifests carrying
  `x-fjord.info.notes` surface a compact **Setup note** banner at the
  top of the install wizard that opens a side-by-side reading pane with
  copyable code blocks. (#415)
- **Create stack stopped option.** Added a **Start after install**
  toggle under **Options > Advanced** in the install wizard so a stack
  can be created stopped for editing `compose.yaml` or `.env` before
  its first start. (#390, #420)
- **Skip stopped apps in update checks by default.** Intentionally
  stopped stacks are omitted from update badges and **Update all**
  unless opted in under **Settings > Updates** (**Check stopped apps
  for updates**). Automatic updates continue to skip stopped apps.
  (#414, #421)
- **Catalog directory and validation.** Replaced hardcoded catalog
  presets with a live catalog directory, validated catalog URLs before
  saving, unlocked external icon fetches, and lifted the catalog picker
  up front when an app exists in multiple catalogs. (#405, #406)
- **Static browser demo mode.** Added an interactive static demo build
  of the UI so users can explore fjord in a browser without a running
  daemon. (#404)
- **AppJail Director volumes and DNS checks.** Preserved explicit
  AppJail Director volume types instead of forcing `nullfs`, switched
  the `appjail-dns` check to an outcome-first live lookup, skipped
  Podman adoption when `podman.sock` is absent, and stripped raw Go
  socket URLs from Podman error messages. (#412, #413)
- **Faster ZFS storage and AppJail polling.** Batched ZFS dataset
  lookups per request so **Settings > Storage** and bulk migration
  scans stay fast on hosts with hundreds of datasets, batched AppJail
  status polls through a single `jls -N` call, and replaced read-only
  `ifconfig` calls with `net.Interfaces()`. (#417, #418)
- **FreeBSD `rcorder` and Linux macvlan DHCP hint.** Dropped static
  engine `REQUIRE` entries from `fjordd.rc` so single-engine FreeBSD
  hosts boot cleanly without `rcorder` warnings, and added an inline
  hint linking to **System > Checks** when Linux macvlan DHCP needs
  `netavark-dhcp-proxy.socket`. (#416)
- **Longer action timeout and graceful `SIGTERM` cancellation.**
  Raised the default install/start/update timeout from 20 minutes to
  2 hours (overridable via `FJORD_ACTION_TIMEOUT`), and switched
  `appjail-director`, `buildah`, and `podman-compose` cancellation to
  send `SIGTERM` first with a 30-second grace period so cleanup
  handlers run before `SIGKILL`. (#422, #427)
- **Security and dependency updates.** Bumped the Go toolchain to
  1.26.12 (`golang.org/x/net` v0.64.0, `golang.org/x/crypto` v0.61.0,
  `golang.org/x/term` v0.49.0) and updated UI npm dependencies.
  (#396, #410, #424, #425)

## 0.5.0 — 2026-12-07

Per-app ZFS datasets and restore points, automatic updates with snapshot
rollback, safe network editing, a tabbed System page with full action
history, and two-way Podman netavark switching on FreeBSD.

### Storage & ZFS restore points

- **A ZFS dataset of its own for each new app.** Unconfigured ZFS hosts
  default Welcome Setup's **Storage** step to `/containers` with dataset
  creation enabled, and **Settings** and stack **History** offer one-click
  ZFS App data dataset creation. On hosts where App data lives on ZFS, new
  installs create their own child dataset automatically so snapshots and
  deletes stay scoped to one app. Existing plain-folder apps can be moved
  one at a time from **Settings > Storage** (with downtime and free-space
  estimates, refusing cross-location rewrites that would leave mounts
  outside the dataset) or in bulk through the unified jobs banner. Stateless
  apps are labeled **No app data**. (#315, #336, #339, #342, #353, #376,
  #398)
- **Restore points, manual snapshots, and kept copies.** Each stack's
  **History** tab lists its ZFS restore points with one-click restore (app
  only, or app and data, keeping stopped stacks stopped after restore),
  manual **Save restore point** with an optional note, and a **Keep
  forever** toggle that exempts a snapshot from pruning. Pre-update
  snapshots are pinned automatically when an update or post-update health
  check fails, scheduled pruning skips failing apps, and restore points
  surface any mounts outside the app dataset. Daily restore points run on a
  configurable schedule and retention policy in **Settings**, with per-app
  overrides. Rolling back or starting fresh can preserve current data as a
  kept copy rather than deleting it. (#334, #339, #341, #343, #347, #358,
  #376, #382)
- **Remember kept app data on reinstall.** When a stack is deleted while
  keeping its data, reinstalling detects the existing folder or dataset and
  lets you reuse it or set it aside into **System > Cleanup** (or
  **History > Restore points** on ZFS). (#347, #358)
- **FreeBSD UFS (`vfs`) setup fix.** On FreeBSD hosts without ZFS, Setup
  and **System > Checks** detect Podman's default `driver = "zfs"` mismatch
  and offer a one-click switch to `vfs`, serializing setup probes while
  fixes run. Note: Podman's `vfs` storage driver copies full image layers
  instead of sharing snapshots, so disk usage is significantly higher than
  ZFS and interrupted pulls can leave unreferenced layers behind. (#348,
  #384)

### Automatic updates & history

- **Automatic updates with snapshot safety and version holds.** Automatic
  updates default to off for new installs, with a bulk toggle in
  **Settings** and per-stack opt-in. Before an automatic update runs on a
  ZFS-backed stack, fjord saves a pre-update restore point and
  automatically rolls back if the updated stack fails to come up healthy.
  Skipped versions (`AutoHold`, including rolling `:pkg` and `:nightly`
  builds) stay suppressed across manual update checks and **Update all**
  with a one-click pill to allow them again. (#333, #338, #392)
- **Action history, failed log excerpts, and health notices.** Every stack
  gains a **History** tab recording installs, starts, updates, restores,
  and failures, and **System > History** aggregates activity across all
  apps. Failed actions capture bounded, ANSI-stripped, secret-redacted log
  excerpts so unattended failures explain themselves without digging
  through raw container logs. Repeated unattended restore-point,
  auto-update, and health-recovery failures collapse into counted notices
  in **Settings > Maintenance** and on stack pages. (#312, #326, #337,
  #345, #349, #352, #354, #391)
- **Unified Jobs banner.** Bulk operations (Update all, bulk dataset
  migration) report live progress in a single top banner and keep your
  active tab when moving between stacks. (#353)

### Networking & FreeBSD netavark

- **Safe editing for existing networks.** Each network row on **Networks**
  now has an **Edit** dialog. Idle networks can be edited in full across
  CNI conflists and non-conflist backends; networks with attached apps lock
  breaking fields (bridge, address mode, IPv4 subnet) while allowing safe
  in-place updates to gateway, pool range, IPv6 segment, MTU, and optional
  DHCP segment, refusing any edit that would invalidate a stack's pinned
  IPv4 or IPv6 address. (#360, #362)
- **Expandable attached apps list.** Network rows replace truncated raw
  container-name chips with a clickable count pill (`N apps`) that expands
  an inline list of attached stacks (status indicator, clickable stack
  link, live or pinned IPs, and badges) alongside any external containers.
  (#360)
- **Two-way Podman netavark switching on FreeBSD.** fjord follows Podman's
  active network backend (CNI or netavark), checks the three pf anchors
  netavark needs, moves Podman's DNS server off a taken port 53, runs
  `netavark-migrate`, restores networks and stacks after switching, and
  lets you switch both ways from **System**. (#289, #291, #292, #293, #294,
  #306, #311, #316, #328)
- **External network discovery and boot DHCP retries.** Networks created
  outside fjord appear on open stack pages without a reload, and stacks
  whose network gave no DHCP answer during host boot are retried
  automatically. (#321, #331)

### Interface & installing

- **System page tabs that load immediately.** **System** is split into
  **Checks**, **Cleanup**, and **History** tabs with deep links
  (`#/system/checks`, `#/system/cleanup`, `#/system/history`). Tabs render
  immediately on load and each tab fetches its own data on demand, with
  readiness checks running concurrently under load-resilient timeouts.
  (#346, #351, #359)
- **App page leads with Open.** Stack pages place **Open** front and
  center, use the host's direct IP for published-port **Open** links and
  un-named public URL defaults when fjord is opened through an off-host
  reverse proxy, derive default public URLs from the stack name, and reseed
  default app folder paths when the App data location changes or when
  reinstalling. (#327, #332, #350, #358, #399)
- **Date, time, and timezone preferences.** Choose ISO 8601 or regional
  date formats and 24-hour, 12-hour, or ISO 8601 time formatting in
  **Settings**. Auto-detect the host timezone with an optional override in
  **Settings**, seed stack `TZ` values on install, draft, and adopt, run
  schedules and format timestamps in that timezone, pick timezones from a
  searchable IANA combobox, and check host timezone configuration on both
  FreeBSD and Linux. (#323, #330, #335, #370, #388)
- **Narrow-viewport layout polish.** Prevent horizontal clipping and keep
  status chips, **Open** links, action menus, and Settings tabs usable down
  to mobile phone widths without duplicating list-row failure badges. (#388,
  #400)
- **Generated `base64` secrets.** Manifests can set `format: base64` on
  generated secret variables for apps that require 32-byte base64 keys
  instead of hex. (#340)
- **French translations.** Filled French locale translations across all
  0.5.0 UI strings. (#355, #358, #360, #388, #391, #392, #398)
- **Documentation & security model.** Refreshed `README.md` for 0.5.0 and
  added `SECURITY.md` documenting local socket trust, session
  authentication, secret redaction, and container isolation boundaries.
  (#374, #375)

### Fixes & hardening

- Close active `/exec` WebSocket shells and `/api/events` SSE streams
  immediately when sessions are signed out or passwords change, and reject
  JSON `null` bodies and invalid YAML before writing compose files. (#377,
  #378)
- Capture pre-retag rollback digests only after version writes succeed,
  preserve tags when unpinning digest-only rollback references, keep the
  currently running tag selected when opening **Change Version**, clear
  stale crash-loop markers once healthy, treat clean `exit 0` one-shot
  Podman init containers as healthy, and push fresh stack status over SSE
  before clearing `stack-busy`. (#387, #389, #391, #392)
- Re-sync reverse-proxy upstream targets across port and network changes
  and AppJail addresses, hold the install lock across `applyNameEnv`,
  prune unused external compose networks when moving back to `bridge`,
  install CNI `pf` rules cleanly, recreate changed AppJail services on
  **Apply**, disambiguate shared AppJail bridges, and adopt raw AppJail
  jails cleanly. (#380, #381, #382, #383, #394)
- Fix Linux `nfs://` and guest `smb://` remote volume mounts, add an
  optional SELinux `virt_use_samba` check and one-click fix, label
  `FolderSet` paths and newly provisioned install directories for SELinux,
  prune orphaned compose `volumes:` entries on unmount, and guard stopped
  stack deletes while operations run. (#385, #386, #389)
- Pin addresses and register install names as soon as the stay-up check
  starts (refreshing **Open** immediately via SSE), wait for a newly
  installed names provider to answer before showing **Finish setup**, and
  add the missing history icon on Setup's restore points step. (#369,
  #371, #372)
- Validate ZFS dataset names and snapshot notes strictly and redact secret
  values and empty-user URL tokens across History, failure banners,
  notices, and rollback records. (#352, #364, #379)
- Allow deleting corrupt stacks cleanly, validate network names and NAT
  bridge creation and edit specs server-side, gate hidden IPv6 and DHCP
  range fields on private bridges, and pool the Podman socket HTTP client
  while disabling keep-alives on per-call proxy clients. (#364, #365, #366)
- Require positive ownership before destroying leftover AppJail jails
  during Director teardown, harden AppJail template, network, and tag
  handling alongside Director lock unwedging, and keep pending migration
  state intact if reverting migrated stack paths fails. (#365, #366)
- Update `gorilla/websocket` for `GO-2026-6278`. (#310)
- Ignore synthetic Debian source-only SPDX packages in image SBOM diffs.
  (#344)
- Refuse images without a build for the host architecture before writing
  stack files, and filter the version menu to tags the image actually
  builds. (#309, #322)
- Remember which catalog an app was installed from, fix port prompts and
  Open links around `network_mode: host`, include `appjail-pf` in the
  initial one-click AppJail setup plan, tolerate a slow first start of
  Podman's API service, show saved restart counts in **If unhealthy**, and
  refresh stack status promptly when a busy lock clears. (#299, #305, #307,
  #313, #314, #317, #320, #325, #329, #354, #397)
- Expanded automated Playwright UI and Go e2e test coverage for System
  tabs, ZFS dataset migration, restore points, kept-data reinstalls,
  failure notices, log excerpts, jobs banner, and network editing. (#308,
  #318, #319, #324, #356, #357, #361, #391)

## 0.4.5 — 2026-11-22

- **Turn a banner off for good.** Each banner about the host has "Don't
  show again" beside "Remind me tomorrow". The choice is kept on the host,
  so it holds in every browser. The check stays on the System page with
  its real status and a button that brings its banner back. (#300)

## 0.4.4 — 2026-11-22

Apps open from a browser on the host itself, a Settings tab on every
stack, and a shorter System page.

- **Open works at localhost.** On FreeBSD a published port answered from
  every other machine and hung from the host itself, so fjord opened at
  `localhost` gave Open links that timed out. The step that sets pf up
  for podman now also lets pf redirect the host's own connections, and
  keeps it that way across a reboot. A host that was already set up gets
  a System check for it, and a browser on the host gets a banner with a
  one-click fix. (#296)
- **A Settings tab on each stack** holds Restart, If unhealthy and Group,
  which used to crowd the header. Each still applies the moment it
  changes. A control that is locked says why. (#277, #281, #282)
- **System folds its passing checks into one row,** so what needs you is
  what you see. Click a passing check to read what it is for. (#278, #280)
- The version picker no longer lists per-platform tags such as
  `latest-linux-amd64`. (#279)
- A failed pull says why when podman-compose exits non-zero. (#274)
- A failed install or start keeps its reason. The health check used to
  replace it with "stopped unexpectedly" within a minute. (#287)
- A stack whose compose sets `mac_address` on a service starts again
  after its first start. fjord added a second MAC on the network entry,
  and podman-compose refuses both. (#288)
- A stack that matches a default restart policy changed in Settings no
  longer shows a restart badge on its row. (#283)
- A stack opens at once from the list, and a crash-looping container
  with a long log no longer makes its page hang. (#275)
- Dragging an app icon no longer picks up the image. (#276)
- The packages install the `fjord` command next to `fjordd`. (#272)

## 0.4.3 — 2026-11-13

Update every stack at once, a `fjord` command for the shell, and a fjord
that watches its stacks while nobody has a page open.

### Updates

- **Update all.** When stacks have image updates, the Stacks page and the
  sidebar offer Update all. fjord updates each stack that is behind, one
  at a time. It keeps addresses and records a rollback for each, and each
  badge clears as its stack finishes. Before it starts, a diff shows what
  changes per stack and service: the running and the new version, the
  digest, and the packages from each image's SBOM. Any stack can be left
  out. (#214, #227)
- **Change Version is one job of fjord's.** It writes the new tag and runs
  the update in the daemon. Closing the tab no longer leaves the compose on
  a version the container is not running. (#210, #213)
- **Adopt with replace** starts the new stack in the daemon, with its
  output kept. (#212)
- An AppJail service built from a Makejail pulls its image before it is
  recreated. (#222)
- A rollback runs its checks before it pins the old digest. Unpin works
  while a stack is still being watched after an update. (#261)
- **A failed pull changes nothing.** When an update cannot pull its
  image, the stack keeps running what it ran, and the output says the pull
  failed. Before, podman-compose went on to remove the old container and
  left the app stopped. (#267)

### Safe to leave alone

- **Health and recovery.** A background check looks at every stack's
  restart counts, exit codes, healthchecks, and AppJail jails that came up
  empty. The dashboard says which stacks are in trouble. Each stack has a
  recovery policy: do nothing, restart, or stop, with a cap on attempts and
  a cooldown. An init container that exited cleanly is not counted as a
  failure. (#239, #257)
- **Conditions.** A banner on every page shows host and engine problems
  found by checks that run on a timer and when something changes. A fix is
  re-checked before the banner says it is fixed. Critical conditions cannot
  be dismissed. (#237)
- The update badges refresh on fjord's own schedule, not only when a page
  asks. A catalog that fails to fetch is retried every 15 minutes, not
  every minute. (#253)
- fjordd finishes open requests before it stops. (#253)

### The `fjord` command

- `fjord ls`, `status`, `up`, `down`, `restart`, `update`, `logs -f`,
  `rollback`, `delete`, `install`, `catalog refresh`, `prune` and `exec`
  drive the same API the pages use. Actions stream their output, the exit
  status comes from the checked outcome, and `--json` is there for scripts.
  It ships inside fjordd (`fjordd <cmd>`, or the `fjord` symlink). It signs
  in through a root-only local socket or an API token. (#224)
- `GET /api/apps/<id>/plan` returns the install fjord would do by default:
  paths, folder sets, network, free ports and choices. The wizard shows it.
  The CLI sends it with overrides
  (`--set VAR=x --choice public_proxy=on`). (#221)

### Installing

- **Typed settings.** A setting can be a switch (`bool`), a number with
  limits (`int`), a pick from a list (`choice`), or a size with a unit
  (`size`), in the wizard and in stack settings. A default of `true` or
  `false` is read as a switch without being declared. (#223)
- **The wizard asks before host capabilities a catalog app requests:**
  `privileged`, `cap_add`, `devices`, host namespaces, jail annotations,
  and folders outside App data and the folder sets. A folder the user
  picks is their own choice and is never asked about. `allow.mlock`, which
  .NET apps need, is not asked about. (#263)
- The App Store lists a stack's parts on its card, and searching for a
  part finds its stack. (#216)
- The App Store and the Stacks page have a Cards and List view. (#226,
  #228)
- The wizard's Data row says when an app keeps nothing on this host.
  (#211)

### Names

- A name is given to the stack as it runs, not to edits saved during the
  check. (#262)
- The names prompt skips stacks with no web port, and a stack can be set
  to "Never name this". (#225)
- An app that a hand-made host points at no longer counts as missing a
  name. fjord reaches the host by its addresses when fjord itself is
  opened by name. (#235, #236)
- A names provider set up while no page is open has its certificate pinned
  by fjord's own status loop. (#219)

### Networks, compose and AppJail

- **Set up installs cni-epair v1.2.1.** Older versions sent the host's name
  to the DHCP server for every container, so the router gave each container
  the host's name and the host could lose its own. fjord's host checks warn
  about an installed plugin that does this. On an existing host, press Set
  up once to replace it. (#269)

- Stacks with similar names, such as `paperless` and `paperless-2`, no
  longer share a private network or an epair. Existing networks keep their
  names. (#264)
- Compose edits resolve YAML anchors and merge keys. A service that shares
  an anchor is copied out before an edit writes to it. Moving a service
  between networks keeps its aliases, the stack's own networks and a
  custom default network. (#258, #259, #260)
- Start on boot waits for AppJail's own boot start. A mount edited on an
  AppJail stack is written to its director file. A deleted jail's logs are
  removed. A duplicate start address is retried once. (#208, #209, #218)
- Closing a web shell ends the background processes it left in the jail
  or container. (#217)
- Delete checks that a stack is really down before it removes app data.
  Updates and saves report the engine's real outcome. (#247)

### Security

- The UI is served with a Content-Security-Policy. (#263)
- Catalog URLs must be https, except on the local network. Redirects to
  http are refused. Icons come only from the catalog's own host. (#249)
- Sign-in limits hold against many IPv6 addresses from one network.
  Settings and linked-provider keys are readable by root only. Passwords,
  including ones inside URLs, are redacted from API answers. (#249, #252)
- Host-side hooks in a catalog's `template.conf` are stripped. (#252)
- Releases publish `SHA256SUMS`. (#246)

### Pages

- A stack with unsaved edits asks before you switch away. Late answers no
  longer land on another stack. The event stream reconnects with backoff
  and closes while the tab is hidden. (#248, #229)
- An install whose output ends in an error says so, and does not say
  Done. A dismissed failure stays dismissed. (#263)
- A failed action says so on its Stacks row, such as "Running · Update
  failed". (#268)
- Switching to a stack with no output yet no longer freezes the page.
  (#215)

## 0.4.2 — 2026-11-02

Fixes for 0.4.1, and Set up does two more things itself.

- A name asked for at install is given by fjord, not by the page. The
  wizard's name used to be requested by the browser once the install's
  stream ended, so closing the tab or moving on to the next install left
  the app with no name and nothing saying so. fjord gives it after the
  stay-up check, asks again while the proxy cannot reach the app yet, and
  the install's Output says `t-nm is at https://t-nm.apps.lan` or why not,
  where a page opened later still finds it. Proven with an install through
  the API and no browser open, on the app's own LAN address. (#205)
- An app on its own address says so beside Open: "on its own address: port
  80 is the app's own; 8094 would be this host's". The compose's
  `x-fjord: web_port` is the port the page is published on at the host's
  address, which Open does not use for an app with an address of its own;
  the two side by side read as a contradiction. The saved compose now
  carries a comment above `x-fjord` saying what it is. (#205)
- Set up adds pf's anchors and NAT and names the NIC in rc.conf itself,
  two fewer "Your turn" steps on a fresh FreeBSD host. (#206)
- Go dependencies are kept current by Dependabot, one grouped PR a week; the
  FreeBSD test job proves each bump. (#203, #204)

## 0.4.1 — 2026-11-01

Fixes only, for 0.4.0.

- Jail name resolution works from the first boot. fjord's dnsmasq config said
  `bind-dynamic`, which on FreeBSD binds only the interfaces there at start
  and refuses to start when one is missing; appjail makes a network's bridge
  when its first jail starts, so dnsmasq failed at every boot and on any host
  whose jails were all down, and Set up's button reported "failed to start
  dnsmasq". It now answers on the bridges as they come and go, and still
  nothing on the LAN. (#201)
- Adopting a jail whose environment holds a value like `true`, `1.10` or
  `0755` keeps it a string. appjail-director read the bare value as a
  boolean or a number, and the app refused to start on "True". Every value
  is quoted in the director file now. (#200, jtrotsky)

## 0.4.0 — 2026-11-01

Linux, a sign-in, names and HTTPS for your apps, and a Linux app store.
Proven through the real pages on a FreeBSD host and a Fedora host
(`test/ui`), and by hand on a Debian one.

### Linux
- fjord runs on Linux: Fedora and Debian with rootful podman. Each release
  carries `fjordd-linux-amd64` and `-arm64`, a systemd unit and
  `install-linux.sh`, which checks podman, enables its socket and says how
  to open the firewall. (#149)
- A .deb and an .rpm per arch (`fjord-<version>-linux-<arch>`): installing
  starts fjord and says where to open it, updating restarts it with the
  apps left running, removing keeps `/var/db/fjord`. Installed over
  `install-linux.sh`'s copy, it moves that copy aside. (#163)
- LAN networks on Linux: macvlan with DHCP through netavark's proxy or a
  static pool, the wire probe, and the Open link on the container's own
  address. The host firewall and SELinux are checked at Setup; a folder
  SELinux refuses gets `:z`, and mount options can be set from the page.
  (#149, #155)
- Networks and addresses are read through podman, engines another OS does
  not run are left out, and the store offers only what this OS can run.
  (#149)
- Import a compose project started outside fjord. (#149)

### Sign in
- fjord has an account. The first visit asks for a setup code printed on
  the host; after that every page and the API need a session, which ends
  after 30 days unused. `fjordd passwd` resets it; `FJORD_AUTH=none` keeps
  the old behaviour behind a reverse proxy of your own. There is no
  length rule: a weak password gets a warning and the person decides.
  (#160)
- The password a person signs in to an app with is one they can type, and
  the app's own login shows beside Open ("Sign in"), made up by fjord at
  install or stated as the app's default. (#155)

### Names and HTTPS
- An app that declares it provides names (the reverse proxy from the
  store) gives the others names like `radarr.apps.lan` over HTTPS. Names
  are given, changed and removed from the ▾ beside Open and at install;
  a shield says whether this device trusts the proxy or can resolve the
  names; names follow an app's port and address. Every fjord has an id and
  a name, and a second fjord links to the same proxy by pasting one link.
  The contract is `docs/names-provider.md`. (#156, #161)
- A provider that takes icons (the reverse proxy) is sent each app's icon
  with its name, so its list of names shows the same logos as fjord. Names
  made before get theirs when fjordd starts. (#162)
- A fjord linked to a proxy by hand offers Add names too, from Settings →
  Names. An app that is stopped is not offered a name. (#169, #192)

### A Linux app store
- 183 linuxserver.io apps, each one installed and checked on a Linux host
  before it is offered; a fresh Linux install starts with that catalog,
  FreeBSD with daemonless's. Optional settings are offered under Advanced
  and left out when empty; an app whose default port is taken starts on a
  free one; a value typed in .env reaches the app in one click. (#149,
  #155)
- daemonless images built for Linux too are offered there: the reverse
  proxy and the pkg cache. (#169)

### AppJail
- Roll back, pin and change one service's version; updated jails are
  watched to stay up as containers are; jail name resolution is set up in
  one click without an open resolver; a stale director lock no longer
  wedges a stack. (#139, #140, #149)

### Updates and versions
- An offer is one you can take: no pre-release, no other flavour, one
  major at a time, and a rolling tag gets no tag offer. A database whose
  data is tied to its major (postgres, mongo, elasticsearch, opensearch) is
  never offered the next major, nor given it by auto-update; that one you
  change by hand after a dump and restore. (#190)
- Change Version says why it has no versions and offers Try again; the
  custom tag field is always there. (#191)
- Images whose tags carry the arch in front (`amd64-2.11.0`, `arm64v8-`,
  `arm32v7-`, as linuxserver's do) have their versions again; before,
  every train came out empty and Change Version said "No published tags".
  (#193)

### Adopt
- The dashboard says when there are containers to adopt, and the
  sidebar's + offers the store, Adopt and a blank stack. (#183, #185)
- Adopt takes the container over, restarting it once; the Open link uses
  the port the app is published on; fjord's own jails are skipped before
  inspecting them. (#174, #175, #182)
- A stack started by podman-compose 1.3.0 (Debian 13) shows all its
  services: that version labels a container `com.docker.compose.service`
  only, which left every service whose container name differs from its own
  without a container. (#194)
- An imported project's Open link goes to the service with a web page,
  not its database: it used to take whichever container podman listed
  first. (#196)

### Networks
- A network a stack's compose declares shows as the stack's own, made by
  its compose, where it said "not on this host". (#198)
- A pool skips an address another machine on the wire holds, checked
  before each use; it used to hand out one a host already had, and break
  on every recreate. (#186)
- + interface can add the built-in bridge beside a LAN network. (#187)
- An app on its own LAN address gets an Open link without a mapped port.
  (#178)
- The networks list no longer runs a scan that could never stop it. (#177)

### Logs
- Every daemonless app fjord installs prints its startup logo in full
  color in the Logs tab, on podman and on AppJail; a stack that sets
  `DAEMONLESS_BANNER` itself keeps its own choice. (#195)

### Fixes and small things
- New stacks can be created again: Create refused every one with "files
  did not load". On Linux a new stack starts from alpine, not FreeBSD's
  base image. (#167)
- Adopting a container takes the store app's web port only when it runs
  that app's image; otherwise the image's own. (#168)
- Running `install-linux.sh` again upgrades fjord: it restarts fjordd,
  where the old one kept running. A host installed by hand before
  2026-10-26 should run it once: its unit stopped every app with fjordd.
  (#169)
- The names provider's row says Finish setup only before its setup is
  done. One set up before that fjord cannot reach (a certificate, a
  timeout) says so in words, and the page keeps checking after fjord
  itself did not answer instead of staying stuck until a reload. (#164)
- Apply recreates only what changed, and a second Apply during the first
  one's check takes over. A save during an install or an update is kept.
  Two installs at once get different names. (#142, #146, #147, #148, #149)
- A restart policy per stack, chosen on the page; a stack it leaves down
  at boot reads as stopped. (#134)
- `service fjordd restart` waits for the old fjordd to let go of its
  pidfile instead of failing to start. (#159)
- A stopped container adopted with replace stays stopped. (#154)
- The doctor checks that crash restarts can work (fdescfs) and that
  podman's API service is not older than podman; the Shell tab explains a
  missing shell or a stale service and offers the restart. (#136, #150)
- Install says what it downloads before Install; optional fields are
  marked. (#137, #138)
- A busy stack's status line names the step it is on; the restart choices
  have their words again. (#179, #180)
- Logs show the colors an app writes them in. (#188)
- The doctor works out host or container mode without building every
  check. (#176)
- Releases: the package step installs nfpm with the Go it needs, and the
  nightly tag moves only after the upload succeeded. The UI tests read an
  action's output from the page, wait for load rather than a quiet
  network, and say which host they need. (#166, #181, #184, #189)
- Folders are never a system folder, never follow a planted symlink, and
  an app's secrets are kept where its container cannot reach. (#149)
- The sidebar is a drawer on phones; the Shell tab is readable in light
  mode; a long status line no longer runs under the buttons. (#133, #149)
- A page load says Loading until the stack list arrives, instead of "No
  stacks yet" on a host that has stacks; a list that fails to load says
  so, with Try Again. (#171)
- The stack list no longer looks over the host's network interfaces once
  per stack: at 18 stacks on FreeBSD it answers in 0.2 s instead of 2.3 s,
  and the first stack shows in about half the time. (#170)
- A proxy linked by hand stays this fjord's names provider when the store's
  reverse proxy is also installed here; the installed one's key may be one
  the proxy dropped, which turned every name back into an address. (#172)

## 0.3.2 — 2026-10-21

Fixes only, for 0.3.1. New work goes into 0.4.0 (Linux).

- Apply after a save recreates only the services you changed. It recreated
  every container in the stack: podman-compose tears all of them down when
  any one's configuration differs from the file's. A second Apply during the
  first one's stay-up check now takes over instead of being refused. (#149)
- Two installs started at the same time no longer get the same stack name,
  the second writing over the first. (#146)
- A save made while an install is still checking its app stays up is kept,
  not put back to the install's copy. (#142)
- Adopting a jail with no network no longer gives it network "NETWORKS" at
  address "NETWORK_IP4". (#143)
- The Shell tab is readable in light mode. (#133)
- The Shell tab says to restart podman's API service when a podman upgrade
  left it unable to start shells, and stops retrying instead of looping.
  (#150)

## 0.3.1 — 2026-10-14

Stack choices, AppJail catching up, and fjord saying what is wrong instead
of making you find it. Proven on a test host through the real pages and the
install API, on both engines (`test/ui`, `test/e2e`).

### Stack choices
- An app can ask a question at install: which **database** (SQLite,
  PostgreSQL, MariaDB or your own), or which **parts** (Immich's machine
  learning, its public sharing proxy). The default answer is selected; the
  wizard's networks and options follow the pick, and the database's
  password is made up for you. (#69, #72, #79)
- Choices work on **AppJail** too: each option carries its AppJail form, the
  jails it adds find each other by name, and an install the bundle cannot
  run is refused before anything is saved. (#84, #92, #93)

### AppJail
- Host networking is a choice like any other. (#71)
- Update one service without restarting the whole stack. (#73)
- Jails on one network resolve each other by name (appjail-dns and dnsmasq;
  Setup checks both). (#93)
- Folders mount as podman's do: no copy-out that failed on an empty image
  folder, and each service gets its own folder. (#93)
- The version you pick reaches the jail when a choice adds a database, and
  Change Version works on such a stack. (#96)
- A jail with an address on your LAN gets its Open link. (#97)
- An install says how many jails it will build (AppJail builds them one at
  a time) and counts them off as it goes. (#109)
- An app whose AppJail bundle has no jail for one of its services (librenms's
  database) is held in the wizard with the reason, not refused after Install.
- A stack put on your LAN finds its own parts: immich's server reaches its
  database, cache and machine learning by jail name. A jail that takes a
  DHCP lease keeps the jail resolver, and an app's database stays private
  when the install names one network for the whole stack.
- A stack of several jails shows its live state instead of "appjail is
  busy": its jails are checked at once, and a jail on two networks gets its
  LAN address and Open link.
- The Variables panel reads a director file's `${VAR:default}`: a variable
  with a default, or one set in .env, is no longer listed as missing.
- Delete with its data removes a single AppJail app's folder. Its folders are
  read from the director file, which is what runs, so another stack's delete
  and the leftover-data check also see them in use.
- A stack's parts find each other when a hostname is named inside another
  value: grimmory's `DATABASE_URL` names `MARIADB_HOSTNAME`, which was left
  out of the jail's .env, so grimmory looked for its database in its own jail.
- A jail on its own LAN address is checked on its ports, not its log: authelia
  read "crashed" for minutes while serving, from a line logged before its
  cache was up.

### Install and your data
- A stack's data folder is named after the stack, so a second copy of an app
  never shares the first one's folder. Reinstalling under the same name finds
  the kept data and reuses its passwords instead of locking the app out of
  its database. (#94)
- A port another running stack publishes is refused at install, whatever
  the engine. (#95)
- A taken port or address is refused before anything is saved, with the
  whole reason in the wizard. It used to leave the stack saved and stopped,
  and the wizard showed only "pre-flight failed".
- On a network that gives an app its own address, the wizard shows the app's
  own port instead of a port field that would do nothing. (#99)
- A **public URL** field (the address an app is opened at, for the links in
  the mail it sends) is suggested from where the app lands and checked
  before install. (#103)
- A token only you have (cloudflared's tunnel token) starts empty and up
  front, and Install waits for it. The catalog's placeholder was filled in
  under Advanced, installed, and the app crash-looped.
- A host-network stack finds its parts at 127.0.0.1. (#78)
- A part that is on or off (Immich's machine learning, its sharing proxy) is
  one switch. With bridge, host or none as the default network, the app
  installs as it ships instead of on the first LAN. (#107)
- Immich with its sharing proxy switched off installs; the network plan
  named the part that was off. (#110)

### fjord says what is wrong
- A failed start says why, not "exit status 125"; podman's errors are in
  plain words. (#82, #83, #85)
- A crash loop shows the app's own error line ("service.publicurl must
  include http:// or https://"), in the output, on the service and in the
  failure banner. (#102)
- The status beside a failed action carries the reason instead of "HTTP 409"
  or "see Output"; the stack page says services, not containers. (#101)
- No false "crashed" while an app waits for its database on first boot, and
  a crash loop at install raises the failure banner. (#86)
- A pull that cannot fit is refused before it starts, with the space it
  needs. (#88)
- Start on boot says what came up; a busy stack says what it is doing and
  for how long. (#87)
- Changing a password the stack was set up with warns that the database
  still has the old one. (#91)
- A status not known yet is a grey "checking", not a red failure. (#80)
- Setup no longer calls a podman API socket "ok" after podman was removed. (#90)
- Setup sets the host's timezone (the one your browser is in) with the rest,
  and its by-hand fix pastes cleanly: it used to start `tzsetup`'s menu,
  which swallowed the rest of the pasted block.

### Faster pages
- Pages never wait on a busy engine: they show the last known state, marked,
  while a pull holds podman. (#77)
- A container's last log lines come from podman's API, not a command per
  container. (#98)

### Networks
- A stack's private network is not offered as the default for new installs.
  (#89)
- A jail on two networks shows its address on each, so the stack page has
  the right link to open. (#108)
- fjord's network probe no longer takes the host's name in your router's DNS
  (it asked DHCP under the host's name; the matching cni-epair fix is
  v1.1.3). (#100)
- An up stuck waiting on a service that failed is stopped, with the
  service's error. (#76)
- Setup warns when `ifconfig_DEFAULT` asks for DHCP: it runs dhclient on
  every interface that appears, container interfaces included. The fix names
  your real interface instead.

### Security
- fjordd answers only to this host's own names (DNS rebinding). (#74)
- One lock per stack around its state, so two actions cannot interleave.
  (#75)

### Also
- Editors, Output and Shell follow light mode (#70); Dismiss on a failure
  banner lasts past a reload (#68); a slow inspect during the health watch
  is not a container that is gone (#67); docs for 0.3.0 and AppJail LAN
  networks (#65, #66).
- A nightly pre-release of main, published only when its tests pass. (#81)
- A stack of several apps has a menu beside Open listing each one; the
  dashboard says how many more. (#106)
- The Update panel compares like with like: an app's own new version is one
  change, not one package removed and another added. (#111)
- A stack saved without an engine gets the default one.
- A delete cut short by a fjordd restart is finished when fjordd starts,
  instead of the stack coming back up. (#105)
- The check that an updated or installed app stays up no longer holds the
  stack: the actions come back as it starts, and using one ends the check,
  like Ctrl-C. An app that crashes on its own still fails the update.
- Updating a stack you stopped leaves it stopped: the new images are pulled
  and Start runs them. It used to start the stack (tailscale came up on its
  own). One that crashed or failed to install still comes up.
- A required secret left empty is made up at install (64 hex characters) and
  named in the output; it was the catalog's placeholder ("changeme",
  "your-encryption-key-here"). Secrets only you have (a tunnel token) say
  `generate: false` and are asked for as before.
- Why Install is greyed out is written beside it, not only in its tooltip. A
  required address that can't be filled in yet (the app's own address on a
  DHCP network is known once it starts) says to type it, or to use bridge.
- The install wizard says "checking engines…" and holds Install until it
  knows the host's engines; it said "podman" meanwhile, and an engine picked
  early was overwritten, so a stack could land on the wrong one.
- The version or channel picked at install moves only the app's own image. A
  database a choice added lost its pin: postgres:17 came up as
  postgres:latest, a later major than its data.
- A stack's services show their own app's icon, in the Services list and the
  Open menu (crafting-apps: ten blank squares). The Logs tab's Services menu
  has All and None, and "only" on each service.
- An AppJail stack left on the host's network no longer fails `up` with
  "expose requires the following options: virtualnet": a jail with no
  virtualnet drops its expose lines (woodpecker, paperless-ngx, redis).
- The App Store search finds an app by its id too, dashes and spaces alike:
  "uptime-kuma" found nothing (the name is "Uptime Kuma").
- A stack saved through the API without naming an engine runs on the
  default one; every start failed with "no container engine is available
  on this host". The page always named one.

### Known limitations in 0.3.1
- **No authentication.** Anyone who can reach port 3567 can run containers
  as root. Keep it on a trusted LAN. Authentication is 0.4.1; Linux comes
  first, in 0.4.0.
- AppJail: no rollback or health watch after an update yet; the built-in
  bridge cannot sit next to a LAN network on one jail. 0.3.5.
- A private network is not isolated from other stacks on the same host, only
  unreachable from your LAN. 0.3.6.
- **Packages.** AppJail stacks need appjail 5.5 or newer and container name
  resolution needs cni-dnsname; until the 2026Q4 quarterly packages are
  built, both come from the `latest` package set.

## 0.3.0 — 2026-10-02

Networks that work, updates you can trust. Everything here was proven on a
test host through the real pages: the containers, the addresses, what
answers (`test/ui`, `test/e2e`).

### Updates you can see into and undo
- The **Update** panel says what each service would get, in plain words
  (a new build of the same version, a patch, a minor or a major), and lets
  you tick which ones to update. Version bumps are offered per release train,
  and you can change to any published version. (#14, #15, #19, #26)
- After an update fjord watches the new container for 30 seconds and marks
  the update failed if it crash-loops; **Roll back** returns to the previous
  image. (#14)
- An update recreates the container so the new image is really the one
  running; the containers are asked, not the exit code. (#4, #49)
- **Apply** after a Save recreates exactly the services the Save changed and
  confirms it, even when an open exec session refuses the teardown. (#49)
- A version with no build for this host (an amd64-only tag on arm64) is said
  in the wizard and in Change Version, refused by the API, and the engine
  judges the pulled image before anything is torn down. (#52)
- AppJail stacks: update detection for jails, director projects included.
  Whole-stack updates only in 0.3 (see limits). (#16)
- fjordd saves its own state before a new version of itself starts,
  under `/var/db/fjord/backups/`. (#20)

### Networks that work
- LAN networks with the cni-epair plugin: a service gets an address of its
  own on your network, by DHCP, from a pool, or typed in. (#7, #9)
- Addresses stay put: the address (pool) or MAC (DHCP) is pinned the first
  time a service starts; an address another stack has is refused on Save and
  at start. (#19, #24, #28)
- **Type** per service: networks, host or none. The built-in bridge can sit
  next to a LAN network and a service on the bridge keeps its published
  ports. (#40, #44)
- **New Network** asks the wire: a caged DHCP probe fills in the subnet and
  gateway of a bridge the host has no address on, and a subnet that is not on
  that wire is refused. Networks that disagree with their wire are flagged,
  and the answers are kept across restarts. (#45, #48)
- **Open** goes to the address on your LAN, never a stack's private one; a
  one-service app gets no private network. (#46, #47)
- A stack's private network goes with the stack; one left over from before
  reads as left over and can be deleted. (#45, #51)
- IPv6 segments on pool and static networks. (#12)
- When a DHCP network never answers, the start says so in plain words. (#36)

### Setup and the host
- **Setup**: one screen that gets a fresh host ready, one thing at a time,
  with an **Install** button for what fjord can fix itself (cni-epair, pf
  anchors, services) and a "Your turn" card with the commands for what it
  leaves to you. (#31, #33)
- Host checks: NAT for bridge containers out of every network the host is
  on, safe to run again (#34); ocijail by patch level (#35); a podman service
  older than its packages (#11); a timezone for AppJail (#39); git and rage
  when a stack needs them (#17); jail name resolution needs dnsmasq answering
  with appjail's config, not just appjail-dns running (#56).
- **Adopt** reads `podman create` lines and AppJail arguments, and reports a
  stack that did not start. (#32)

### Stacks
- Busy while installing or updating: not a problem, a second action is
  refused, the greyed buttons say why. (#47, #50)
- A failed action is a banner on the stack page with the reason, and a line
  in fjordd's log, until the next action succeeds. A service with no
  container says "no container" instead of a yellow dot. (#53)
- **Delete** says what it removes; app data is kept unless you tick it, and
  **System → Left-over app data** finds folders earlier deletes left. (#21)
- The compose tab shows each `${VAR}` with its value from `.env`, and a
  Variables panel edits them. (#22)
- A second copy of an app gets folders of its own, and a folder inside
  another stack's directory is refused. (#54)
- Stack list filter (Running · Stopped · Problems · Updates) and a one-line
  health summary (#25); group by network (#3); dark and light theme (#2);
  Audiobooks and Ebooks folder sets (#23).
- The keyboard reaches what was mouse-only: store cards, the stack name,
  the resize sashes. (#57)
- The Output pane shows an action this page did not start (another tab, the
  API, start on boot, a reload), and follows it until it is done. (#62)
- A service whose app keeps crashing inside a container that stays up reads
  as crashed, with the reason, not running; an update that leaves it so is a
  failed update. (#64)
- A service alone on the built-in bridge shows eth0 once it runs, not
  "on create". (#60)

### Fixes
- The App Store keeps the network picked in the wizard (#37); wizard,
  Services tab and Networks page fixes (#41); rc3 review fixes for adopt,
  pf and setup (#38); SBOM reads cosign 3 bundle attestations (#43); the
  dev proxy no longer rewrites Host (#1). From rc4: the SBOM diff reads
  bundles as ghcr serves them, AppJail installs on the default network again,
  and Change Version works on an image whose tag is a variable. (#59)

### Testing
- `scripts/e2e.sh <host>` runs the Go end-to-end suite against a live fjordd
  and checks for leftovers (#19, #27, #29). `scripts/ui-tests.sh <host>`
  runs the browser tests through the real pages (#55), now with the day-one
  install on each engine's default network (#61) and an update through the
  panel end to end (#63).

### Known limitations in 0.3
- **No authentication.** Anyone who can reach port 3567 can run containers
  as root. Keep it on a trusted LAN or bind it to loopback and use SSH.
  Authentication is 0.4.
- AppJail stacks update as a whole: no per-service update, rollback, version
  change or health watch yet; the built-in bridge cannot sit next to a LAN
  network on one jail; a network added on the Services tab after install
  gets no second address. All 0.3.5.
- A private network is not isolated from other stacks on the same host, only
  unreachable from your LAN. 0.3.6.
- IPv6: no SLAAC on DHCP networks; v6 segments on pool and static networks
  only. 0.3.6.
- Linux hosts are not supported.
- **Packages.** AppJail stacks need appjail 5.5 or newer and container name
  resolution needs cni-dnsname. Until the 2026Q4 quarterly packages are
  built, both come from the `latest` package set; on quarterly, fjord runs
  podman stacks and Setup says what is missing for the rest.
