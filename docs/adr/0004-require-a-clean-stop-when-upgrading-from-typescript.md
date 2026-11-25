# Require a clean stop when upgrading from the TypeScript tunnel manager

Before upgrading, stop the TypeScript manager so it can run the recorded down hooks and remove the interface, routes, and firewall rules it owns. This keeps legacy teardown with the manager that created those resources. After a clean stop, the Go manager can start from the saved configuration in SQLite.

If an upgrade leaves an unfinished legacy teardown or an unresolved hook failure, wg-easy keeps the VPN down and the admin panel available with an explanation of the required repair. A hook failure recorded on the configuration volume still requires attention when the old interface is already gone.
