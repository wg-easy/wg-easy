# Tear down the tunnel after a process crash

A crash of the Go tunnel manager, `wireguard-go`, or `amneziawg-go` triggers a full teardown followed by normal startup. Teardown uses the previous tunnel’s recorded ownership, settings, and down hooks. Startup uses the latest saved configuration, so a crash can activate a pending port, uplink, or subnet change. This gives all three processes the same recovery path.

Node supplies a fresh startup configuration from SQLite, including peer addresses for the saved subnets. This also applies when Go survives a userspace backend crash, since its last live update may predate a staged subnet change.

If the outcome of `PostUp`, `PreDown`, or `PostDown` is uncertain, the manager cleans up the resources it can verify and keeps the tunnel down until an administrator inspects the hook’s effects and requests a restart. The admin panel remains available for repair. Each recorded down hook runs at most once.
