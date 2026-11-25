# Use managed forwarding and NAT for new installations

On a new installation, the Go tunnel manager will install the default forwarding and NAT rules through nftables. Existing installations will keep using their saved server hooks for this purpose until an administrator opts into managed rules. The database stores the forwarding and NAT hooks as editable commands, and an empty or modified hook may represent a deliberate routing policy.

Per-client filtering is a separate setting in both modes. The Go port will implement the current destination lists and their inheritance from client or global Allowed IPs. When filtering is enabled, traffic must remain blocked if the manager cannot establish the required restrictions. Changes to the firewall policy model are deferred to a separate project.
