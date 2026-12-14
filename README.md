# GoMux Relay

English | [中文](README.zh-CN.md)

When your phone and your computer are on different networks, [GoMux](https://gomux.pages.dev)
connects them through a relay. GoMux uses its official relay by default; you can also run your own
on a server.

- **Forwards, can't read**: terminals, chats and screens between phone and computer are
  end-to-end encrypted; the relay only passes them on.
- **TURN built in**: when the phone views the computer's screen over mobile data and a
  direct connection is impossible, the video goes through the relay.

## Two modes

| | `ws://IP` | `wss://domain` |
|---|---|---|
| You need | A Linux server with a public IP | Plus a domain whose A record points at the server |
| Address to put in GoMux | `ws://SERVER_IP:9876/` | `wss://DOMAIN/` |
| Relay ports | TCP 9876 | TCP 443, plus TCP 80 (for the certificate) |
| Certificate | None needed | Obtained and renewed automatically |
| Phone/computer to relay | Not encrypted (the content itself is end-to-end encrypted) | TLS |

Both modes include TURN, which also uses UDP and TCP 3478 and UDP 50000–50999.

**Which one**: no domain — use `ws://IP`; it works as soon as it is installed. Have a
domain — use `wss://domain`: port 443 is open almost everywhere, and some office networks
allow nothing else.

**Servers in mainland China**: cloud providers check the ICP filing on common web ports
such as 80, 443 and 8080 and block domains without one — that's why the relay defaults to
port 9876. `wss://domain` mode needs 80 and 443, so the domain must be ICP-filed; without
a filing, use `ws://IP` or a server outside the mainland (e.g. Hong Kong).

## Install

Run one command on the server; it asks no questions. It installs a service that starts on
boot, turns TURN on, opens the ports in ufw or firewalld if one is running, and prints the
address to put in GoMux.

### `ws://IP`

```sh
curl -fsSL https://github.com/gomux-app/gomux-relay/releases/latest/download/install.sh | sudo sh
```

When it finishes (it finds the IP itself):

```
  Put this address in GoMux:  ws://203.0.113.7:9876/
```

### `wss://domain`

1. At your DNS provider, add an A record for the domain pointing at the server's public IP.
   With a CDN such as Cloudflare, turn its proxy off (DNS only), or TURN won't connect.
2. Run this, replacing `YOUR_DOMAIN` at the end with your domain:

```sh
curl -fsSL https://github.com/gomux-app/gomux-relay/releases/latest/download/install.sh | sudo sh -s -- --domain YOUR_DOMAIN
```

The installer first checks that the domain points at this server and stops with an
explanation if it doesn't; then it gets the certificate and prints:

```
  Put this address in GoMux:  wss://YOUR_DOMAIN/
```

If nginx or Caddy already uses port 80 or 443, keep it and let it pass traffic to the
relay: see [Behind nginx or Caddy](docs/self-hosting.md#behind-nginx-or-caddy).

### Cloud servers: security group

Cloud providers (AWS, Tencent Cloud, Alibaba Cloud, …) have a **security group** in their
web console that the installer can't change: allow the ports above there. Don't forget
UDP — a security group without UDP is the most common reason TURN "is on but doesn't work".

## Put it in GoMux

Everything is in GoMux's settings on the Mac:

- **This Mac**: Settings → Phone → Relay, paste the address, press Return, then click
  **Restart**.
- **The phone**: nothing to do. It picks up the new address the next time it connects to
  the Mac; if it can no longer connect, scan the pairing code again on the phone.
- **Remote hosts managed by GoMux** (Linux servers etc.): Settings → Remote Hosts → the
  host → Relay, fill it in and click **Switch**.

To go back to the official relay, clear the address. To use no relay at all, set it to `none`
(the phone then reaches the Mac only on the same LAN or tailnet).

## Check

- Open `http://SERVER_IP:9876/health` in a browser (with a domain,
  `https://YOUR_DOMAIN/health`): `{"ok":true}` means the relay is running.
- Turn off Wi-Fi on the phone and open the computer's screen in GoMux over mobile data:
  the green line in the bottom-left corner shows the connection and how many frames arrive.

## Build it yourself

For when you have no Linux server or don't want the installer. Go 1.26 or newer:

```sh
git clone https://github.com/gomux-app/gomux-relay && cd relay
go build -o gomux-relay .
./gomux-relay -addr :9876 -data-dir ./data -turn
```

That gives you `ws://IP:9876/`. For a domain, replace `-addr :9876` with
`-domain YOUR_DOMAIN`.

For macOS, Windows and FreeBSD you can also download a ready-made binary from
[Releases](https://github.com/gomux-app/gomux-relay/releases) and use the same flags.

Manual systemd setup, all flags and troubleshooting: [docs/self-hosting.md](docs/self-hosting.md).

## Security

- **End-to-end encryption**: content between phone and computer is encrypted and
  decrypted only at the two ends; the relay, its host and the network can't read it. This
  is the same for `ws://` and `wss://`. The screen goes over WebRTC and stays encrypted when
  relayed through TURN.
- **`ws://` and `wss://` differ only on the hop to the relay**: with `ws://`, someone on
  the network can see which devices use the relay and the key the computer signs in to it
  with. With that key they could impersonate the computer and keep it off the relay, but
  not read anything. If that matters, use `wss://`.
- **Computer identity**: a computer registers its key on its first connection; anyone
  later claiming to be it is refused.
- **TURN can't reach private networks**: it only relays to public addresses — loopback,
  private ranges and cloud metadata addresses are refused — with a per-computer cap.
- **Abuse limits**: authenticate within 15 seconds; at most 64 connections per IP;
  pairing codes are never logged.

Found a vulnerability? Report it privately via **Security → Report a vulnerability** on
this repository instead of opening an issue.

## License

[AGPL-3.0](LICENSE). If you run a modified relay as a service for others, you must offer
them its source.
