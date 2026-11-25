# wg-easy

wg-easy manages a VPN interface and the clients that can use it.

## Language

**Tunnel manager** — The component responsible for bringing the VPN interface up, applying changes to a running tunnel, recovering after an interruption, and taking the interface down. It owns the routes and firewall rules that wg-easy installs for the tunnel.

**Staged interface settings** — The saved listen port, uplink device, or tunnel subnets that will take effect on the next startup or explicit interface restart. Live peer changes use the active settings in the meantime.

**Server hook** — An administrator-supplied command that runs on the VPN server at a particular point in the tunnel lifecycle. Existing installations can use server hooks for forwarding and NAT.

**Per-client firewall** — The server-enforced policy governing which destinations a client can reach through the tunnel, including services on the VPN server itself.
