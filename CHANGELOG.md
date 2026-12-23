# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

Before updating, follow the [15.5 upgrade guide](docs/content/advanced/migrate/from-15.5-to-15.6.md) and back up the entire configuration volume with wg-easy stopped. [Development images](docs/content/advanced/migrate/index.md#development-images) require a clean shutdown. Finish any pending cleanup with the image that created the recovery files.

### Added

- The redesigned [client dashboard](docs/content/guides/clients.md) supports pagination, status and expiry filters, more sort options, and bulk enable, disable and delete actions.
- Clients can keep their private key on the device and download a [configuration template](docs/content/guides/clients.md#share-a-configuration). You can rotate key pairs, replace device public keys and add, rotate or remove preshared keys.
- Set an expiration time as well as a date, choose an explicit VPN gateway address, or leave the MTU blank for automatic detection.
- Read OAuth client secrets and the unattended setup password from [mounted files](docs/content/advanced/config/optional-config.md#docker-and-podman-secrets).
- [Prometheus and JSON metrics](docs/content/advanced/metrics/prometheus.md#when-live-statistics-are-unavailable) now expose `wireguard_stats_available` so monitoring can distinguish unavailable statistics from offline clients.
- Added Hungarian and European Portuguese translations.

### Changed

- **Unstable API** — [`GET /api/client`](docs/content/advanced/api.md#list-clients) returns a page of clients and a total count. Scripts that expect an array must read `clients` and request subsequent pages.
- A Go manager now runs WireGuard and AmneziaWG directly. Changes to the listen port, uplink, address ranges, server hooks and some gateway or AmneziaWG settings [require an interface restart](docs/content/guides/admin.md#save-or-restart). [`GET /api/health`](docs/content/advanced/api.md#tunnel-status) reports tunnel readiness.
- [Server hooks](docs/content/guides/admin.md#hooks) run in separate Bash shells, preserve line breaks and receive a private `$CONFIG_FILE`. Review comments and file paths before upgrading.
- The [per-client firewall](docs/content/guides/admin.md#per-client-firewall) also filters access to services on the VPN server. It requires conntrack reply matching for each enabled IP family, even without routed sites.
- The container falls back to `iptables-nft` when `iptables-legacy` is unavailable.
- wg-easy validates saved routes, endpoints and AmneziaWG settings more strictly. You can [repair invalid peer settings](docs/content/guides/admin.md#repair-invalid-peer-settings) in the client editor while the tunnel is down.

### Security

- With `TRUSTED_PROXIES` configured, [origin checks](docs/content/advanced/api.md#csrf-protection) apply to all writes, including scripts using Basic Authentication.
- [Setup](docs/content/guides/setup.md) requires administrator sign-in before configuring the endpoint or importing a v14 backup. Imports validate all clients, addresses and key pairs before saving.
- Pending client access removals survive process restarts, including keys from unconfirmed rotations.

### Deprecated

- Use [server hook placeholders](docs/content/guides/admin.md#hooks) and direct commands in new hooks. The documented `wg-quick` helpers still work.
- Custom images should put `wireguard-go` or `amneziawg-go` on `PATH`. The `WG_QUICK_USERSPACE_IMPLEMENTATION` override is deprecated.

### Fixed

- A [rejected restart](docs/content/guides/admin.md#when-a-change-needs-attention) preserves client access changes on the retained or restored tunnel. Independent live changes are retried separately.
- Site routes update when peers change. More specific site routes stay in the tunnel, and the firewall allows established replies from routed subnets.
- Recovery omits malformed peer endpoints and site prefixes from generated server configurations while preserving the original values for repair.
- Automatic MTU detection respects the interface in scoped IPv6 endpoints such as `[fe80::1%eth1]:51820`.
- OAuth registration handles duplicate usernames, and a failed release check no longer prevents the app from loading server information.
- Clients imported from v14 inherit the global DNS and Allowed IPs settings.
- Configuration downloads preserve non-ASCII client names. Repeat downloads no longer extend a one-time link's expiry.

## [15.5.0] - 2026-10-24

### Added

- Add trusted proxies (https://github.com/wg-easy/wg-easy/pull/2751)
- AmneziaWG 3.1 support (https://github.com/wg-easy/wg-easy/pull/2804)
- Make WireGuard interface name configurable (https://github.com/wg-easy/wg-easy/pull/2826)

## [15.4.0] - 2026-08-14

### Added

- Support disabling version check (https://github.com/wg-easy/wg-easy/pull/2648)
- OAuth integration (https://github.com/wg-easy/wg-easy/pull/2659)
- Support Table parameter (https://github.com/wg-easy/wg-easy/pull/2721)

### Fixed

- Button styling (https://github.com/wg-easy/wg-easy/pull/2666)
- Escape Prometheus label values (https://github.com/wg-easy/wg-easy/pull/2702)
- Skip ip6tables for firewall when IPv6 is disabled (https://github.com/wg-easy/wg-easy/pull/2701)
- Various bug fixes (https://github.com/wg-easy/wg-easy/pull/2733)

### Changed

- Only set sysctl if needed (https://github.com/wg-easy/wg-easy/pull/2630)
- Improve security (https://github.com/wg-easy/wg-easy/pull/2661, https://github.com/wg-easy/wg-easy/pull/2668, https://github.com/wg-easy/wg-easy/pull/2669)
- Replace mkdocs with zensical (https://github.com/wg-easy/wg-easy/pull/2667)
- Migrate to Nuxt 4 (https://github.com/wg-easy/wg-easy/pull/2660)

## [15.3.0] - 2026-05-18

### Added

- AWG: support for H1-H4 ranges (https://github.com/wg-easy/wg-easy/pull/2480)
- Client Firewall (https://github.com/wg-easy/wg-easy/pull/2418)
- CLI: Show QR code (https://github.com/wg-easy/wg-easy/pull/2518)
- Copy QR code to clipboard / save as png (https://github.com/wg-easy/wg-easy/pull/2521)

### Fixed

- Add trailing newline to Prometheus metrics output (https://github.com/wg-easy/wg-easy/pull/2573)
- Correctly use DEBUG env var (https://github.com/wg-easy/wg-easy/pull/2619)

### Changed

- Hooks are now Textareas (https://github.com/wg-easy/wg-easy/pull/2522)
- Update to Node Krypton (24) (https://github.com/wg-easy/wg-easy/pull/2536)
- Mobile UI (https://github.com/wg-easy/wg-easy/pull/2569)
- Prevent enabling client when expired (https://github.com/wg-easy/wg-easy/pull/2594)

## [15.2.2] - 2026-02-06

### Added

- Added Userspace WireGuard support (https://github.com/wg-easy/wg-easy/pull/2419)

### Fixed

- LangSelector overlapping with Buttons (https://github.com/wg-easy/wg-easy/pull/2434)
- AmnzeziaWG config parameters (https://github.com/wg-easy/wg-easy/pull/2440)
- OpenMetrics help string format (https://github.com/wg-easy/wg-easy/pull/2453)
- Reset 2fa when resetting admin password (https://github.com/wg-easy/wg-easy/pull/2461)

### Docs

- Replace Watchtower with maintained fork (https://github.com/wg-easy/wg-easy/pull/2456)

## [15.2.1] - 2026-01-14

### Fixed

- Icon in Searchbar (https://github.com/wg-easy/wg-easy/commit/458f66818a400f181e2c6326ede077c8793d71f2)
- Interface save not working (https://github.com/wg-easy/wg-easy/commit/48f3fbd715a889e2425702a8a46332f2752aef91)
- Error Messages in Setup (https://github.com/wg-easy/wg-easy/commit/32a055093a76342c40858d8dcf563b0700a8bd48)

## [15.2.0] - 2026-01-12

### Added

- AmneziaWG integration (https://github.com/wg-easy/wg-easy/pull/2102, https://github.com/wg-easy/wg-easy/pull/2226)
- Search / filter box (https://github.com/wg-easy/wg-easy/pull/2170)
- `INIT_ALLOWED_IPS` env var (https://github.com/wg-easy/wg-easy/pull/2164)
- Show client endpoint (https://github.com/wg-easy/wg-easy/pull/2058)
- Add option to view and copy config (https://github.com/wg-easy/wg-easy/pull/2289)

### Fixed

- Fix download as conf.txt (https://github.com/wg-easy/wg-easy/pull/2269)
- Clean filename for OTL download (https://github.com/wg-easy/wg-easy/pull/2253)
- Text color in admin menu in light mode (https://github.com/wg-easy/wg-easy/pull/2307)

### Changed

- Allow lower MTU (https://github.com/wg-easy/wg-easy/pull/2228)
- Use /32 and /128 for client Cidr (https://github.com/wg-easy/wg-easy/pull/2217)
- Return client id on create (https://github.com/wg-easy/wg-easy/pull/2190)
- Publish on Codeberg (https://github.com/wg-easy/wg-easy/pull/2160)
- Allow empty DNS (https://github.com/wg-easy/wg-easy/pull/2052, https://github.com/wg-easy/wg-easy/pull/2057)
- Don't include keys in API responses (https://github.com/wg-easy/wg-easy/pull/2015)
- Try all QR ecc levels (https://github.com/wg-easy/wg-easy/pull/2288)
- Update OneTimeLink expiry on reuse (https://github.com/wg-easy/wg-easy/pull/2370)
- Removed ARMv7 support (https://github.com/wg-easy/wg-easy/pull/2369)

### Docs

- Add AdGuard Home (https://github.com/wg-easy/wg-easy/pull/2175)
- Add Routed (No NAT) docs (https://github.com/wg-easy/wg-easy/pull/2181, https://github.com/wg-easy/wg-easy/pull/2380)
- Add AmneziaWG docs (https://github.com/wg-easy/wg-easy/pull/2108, https://github.com/wg-easy/wg-easy/pull/2292)

## [15.1.0] - 2025-07-01

### Added

- Added Ukrainian language (#1906)
- Add French language (#1924)
- docs for caddy example (#1939)
- add docs on how to add/update translation (be26db6)
- Add german translations (#1889)
- feat: Add Traditional Chinese (zh-HK) i18n Support (#1988)
- Add Chinese Simplified (#1990)
- Add option to disable ipv6 (#1951)

### Fixed

- Updated container launch commands (#1989)
- update screenshot (962bfa2)

### Changed

- Updated dependencies

## [15.0.0] - 2025-05-28

We're super excited to announce v15!
This update is an entire rewrite to make it even easier to set up your own VPN.

### Breaking Changes

As the whole setup has changed, we recommend to start from scratch. And import your existing configs.

### Major Changes

- Almost all Environment variables removed
- New and Improved UI
- API Basic Authentication
- Added Docs
- Incrementing Version -> Semantic Versioning
- CIDR Support
- IPv6 Support
- Changed API Structure
- SQLite Database
- Deprecated Dockerless Installations
- Added Docker Volume Mount (`/lib/modules`)
- Removed ARMv6 support
- Connections over HTTP require setting the `INSECURE` env var
- Changed license from CC BY-NC-SA 4.0 to AGPL-3.0-only
- Added 2FA using TOTP
- Improved mobile support
- CLI
- Replaced `nightly` with `edge`

## [14.0.0] - 2024-09-04

### Major changes

- `PASSWORD` has been replaced by `PASSWORD_HASH`
