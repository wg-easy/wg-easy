---
title: AmneziaWG
---

## Introduction

AmneziaWG changes how WireGuard traffic looks on the network to make it harder to identify. Devices connecting to an AmneziaWG server need a compatible client.

## Activating AmneziaWG

Set `EXPERIMENTAL_AWG=true` to enable automatic detection. wg-easy selects AmneziaWG when it finds the host's AmneziaWG kernel module. Otherwise it uses WireGuard. [AmneziaWG kernel module](https://github.com/amnezia-vpn/amneziawg-linux-kernel-module)

With the feature enabled, set `OVERRIDE_AUTO_AWG=awg` to force AmneziaWG or `OVERRIDE_AUTO_AWG=wg` to force WireGuard. To run AmneziaWG without the kernel module, force `awg` and give the container access to `/dev/net/tun` for the bundled userspace driver.

Custom images need the bundled `amneziawg-go` or a compatible modern daemon on `PATH`. Legacy 1.5 and 2.0 userspace daemons are unsupported. If wg-easy reports missing capabilities, upgrade the daemon or restore the bundled binary and retry. The kernel module has separate checks for the settings it supports. These server checks do not change client version requirements.

## AmneziaWG Parameters

Set server parameters under **Admin Panel → Interface**. The table below shows which values must match on every device and which ones clients can choose independently. [AmneziaWG parameter reference](https://docs.amnezia.org/documentation/amnezia-wg)

- Use whole numbers for `Jc`, `Jmin`, `Jmax` and `S1`–`S4`. When clearing `Jmax`, also clear `Jmin` or set it to zero.
- The `I1`–`I5` signatures are optional. When entering bytes, use two hexadecimal digits per byte, such as `<b 0x01ff>`. [AmneziaWG signature guide](https://docs.amnezia.org/documentation/instructions/new-amneziawg-selfhosted/#how-to-extract-a-protocol-signature-for-amneziawg-15-manually)
- Clear a server parameter to restore its default. Changing or clearing `S4` transport padding requires a fresh interface. Empty and zero are equivalent. Some driver resets also require a restart, including clearing the header protection key on a kernel interface.

When the panel shows **Restart required** for an AmneziaWG change, the current tunnel keeps its transport settings and server MTU. Select **Restart Interface** to apply the saved values together. Clients briefly disconnect. [Choosing the server MTU](../../guides/admin.md#automatic-server-mtu)

Generated profiles already include saved shared parameters. If a change requires a restart, wait for it to succeed before distributing profiles. Update every affected device when the shared settings take effect.

### Parameter Compatibility Table

| Parameter              | Can differ between server and client | Configurable on server | Configurable on client   |
| ---------------------- | ------------------------------------ | ---------------------- | ------------------------ |
| Jc                     | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| Jmin                   | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| Jmax                   | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| S1-S4                  | :x: No, must match                   | :white_check_mark:     | :x: (copied from server) |
| H1-H4                  | :x: No, must match                   | :white_check_mark:     | :x: (copied from server) |
| I1-I5                  | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| HeaderProtectionKey    | :x: No, must match                   | :white_check_mark:     | :x: (copied from server) |
| RandomTrailers         | :x: No, must match                   | :white_check_mark:     | :x: (copied from server) |
| ContentPaddingAddition | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| RekeyAfterTime         | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| RekeyTimeout           | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| RejectAfterTime        | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| KeepaliveTimeout       | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| MaxHandshakeAttempts   | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |
| DisableCookies         | :white_check_mark: Yes               | :white_check_mark:     | :white_check_mark:       |

### AmneziaWG 3.0 and 3.1 Parameters

Leave these settings empty for AmneziaWG 2.x clients. Older clients can reject profiles that include them.

- **HeaderProtectionKey** requires the same nonzero, 32-byte base64 key on the server and clients. wg-easy copies it into client profiles. Set `S1` through `S4` to at least 12 while using a key. Clear the key to disable header protection.
- **ContentPaddingAddition**, **RekeyAfterTime**, **RekeyTimeout**, **RejectAfterTime**, **KeepaliveTimeout** and **MaxHandshakeAttempts** accept a whole number from 0 to 65535 or a range such as `30-90`. With a range, AmneziaWG picks a value at random.
- **RandomTrailers** and **DisableCookies** require AmneziaWG 3.1 or newer. Enable **RandomTrailers** on both ends to add random bytes to handshake packets. **DisableCookies** affects only the device where you set it and stops it from sending cookie replies under load.

## Client Applications

To be able to connect to wg-easy if AmneziaWG is enabled, you must have an AmneziaWG-compatible client. Where an AmneziaWG app is available for your platform, it is recommended to use it rather than Amnezia VPN.

Android:

- [AmneziaWG](https://play.google.com/store/apps/details?id=org.amnezia.awg) - AmneziaWG Official Client
- [WG Tunnel](https://play.google.com/store/apps/details?id=com.zaneschepke.wireguardautotunnel) - Third Party Client
- [Amnezia VPN](https://play.google.com/store/apps/details?id=org.amnezia.vpn) - Amnezia VPN Official Client

iOS and macOS:

- [AmneziaWG](https://apps.apple.com/us/app/amneziawg/id6478942365) - AmneziaWG Official Client
- [Amnezia VPN](https://apps.apple.com/us/app/amneziavpn/id1600529900) - Amnezia VPN Official Client

Windows:

- [AmneziaWG](https://github.com/amnezia-vpn/amneziawg-windows-client/releases) - AmneziaWG Official Client (Requires building from source code)
- [Amnezia VPN](https://amnezia.org/downloads) - Amnezia VPN Official Client

Linux:

- [Amnezia VPN](https://amnezia.org/downloads) - Amnezia VPN Official Client
- [amneziawg-tools](https://github.com/amnezia-vpn/amneziawg-tools) - AmneziaWG Tools

OpenWRT:

- [AmneziaWG OpenWRT](https://github.com/Slava-Shchipunov/awg-openwrt) - AmneziaWG OpenWRT Packages
- [AmneziaWG OpenWRT](https://github.com/lolo6oT/awg-openwrt) - AmneziaWG OpenWRT Packages
