---
title: Home
hide:
    - navigation
---

# Welcome to the Documentation for `wg-easy`

/// info | This Documentation is Versioned

**Make sure** to select the correct version of this documentation! It should match the version of the image you are using. The default version corresponds to [the most recent stable release][docs-tagging].

///

This documentation provides you not only with the basic setup and configuration of `wg-easy` but also with advanced configuration, elaborate usage scenarios, detailed examples, hints and more.

[docs-tagging]: ./getting-started.md#tagging-convention

## About

`wg-easy` is the easiest way to run WireGuard VPN + Web-based Admin UI.

## Contents

### Getting Started

If you're new to wg-easy, make sure to read the [_Getting Started_ chapter][docs-getting-started] first. If you want to look at examples for Docker Run and Compose, we have an [_Examples_ page][docs-examples].

[docs-getting-started]: ./getting-started.md
[docs-examples]: ./examples/tutorials/basic-installation.md

### Using the App

- [Setup](./guides/setup.md): Create an administrator, configure the server endpoint, or import a v14 configuration.
- [Clients](./guides/clients.md): Create and share configurations, monitor traffic, search and filter clients, and apply bulk actions.
- [Admin Panel](./guides/admin.md): Manage client defaults, interface settings, firewall rules, hooks, and metrics.
- [Account](./guides/account.md): Update your profile, password, two-factor authentication, and external sign-in provider.
- [CLI](./guides/cli.md) and [unstable API](./advanced/api.md): Manage wg-easy from the command line or scripts.

### Contributing

[Run the app and preview the docs](./contributing/general.md), [translate the interface](./contributing/translation.md) or [report an issue and submit a pull request](./contributing/issues-and-pull-requests.md).

### Migration

Choose the [upgrade guide for your version](./advanced/migrate/index.md).
