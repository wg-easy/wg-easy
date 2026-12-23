---
title: Migration
---

Choose the guide for the version you are running.

- [Upgrade from 15.5 to 15.6](./from-15.5-to-15.6.md) using your existing configuration volume.
- [Migrate from v14 to v15](./from-14-to-15.md) by importing a `wg0.json` backup during setup.

## Development images

Upgrading from a development build between 15.5 and 15.6 requires a **clean shutdown**. Resolve failed hooks with the old image, stop it and verify that the interface, routes, firewall rules and hook effects are gone. Back up the entire stopped volume, including `.wg-easy`, and keep the exact image for rollback.

If 15.6 reports unfinished cleanup, a hook failure marker or an unsupported journal, stop it. Use the originating build in its original network namespace with the original interface name to finish cleanup. Leave the recovery files intact. **Restart Interface** in 15.6 cannot clear them. For rollback, restore the matching pre-upgrade backup and reapply later access and key changes before reconnecting clients.
