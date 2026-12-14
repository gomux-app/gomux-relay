# Install links

Install links let a desktop (`gmx`) lend a built iOS app to a phone that is not on its network. The
relay stores nothing; every byte range the phone's installer asks for is fetched from the desktop on
demand. Code: `shares.go` (tests: `shares_test.go`).

## Flow

1. `gmx phone install --link <app>` packs an .ipa, then `POST /v1/shares` → `{token, url, expiresAt}`.
2. `gmx phone serve` long-polls `GET /v1/shares/<token>/wait` and answers each request with
   `POST /v1/shares/<token>/data/<id>` (the bytes `start…end` of the ipa or the icon).
3. The phone opens `https://<relay>/i/<token>`; iOS reads `manifest.plist` and downloads `app.ipa`
   (Range requests), each streamed from the desktop through the relay.
4. Links last 30 minutes, or until `DELETE /v1/shares/<token>` or a relay restart (links live in memory).

## API

Desktop side, authenticated with `X-GoMux-Device` + `X-GoMux-Key` (the relay key the desktop
registered on its control connection, see `identity.go`):

| Request | Answer |
| --- | --- |
| `POST /v1/shares` `{bundleId, version, build, title, size, iconSize}` | 201 `{token, url, expiresAt}` |
| `GET /v1/shares/<token>/wait` | 200 `{id, kind: "ipa"\|"icon", start, end}`, 204 nothing yet (held up to 50 s), 410 link gone |
| `POST /v1/shares/<token>/data/<id>` | body = those bytes |
| `DELETE /v1/shares/<token>` | link removed |

Errors are `{"error": code, "message": text}`: `unauthorized` (401), `too_large` (413), `disabled`
(404, install links off), `not_found` (404), `too_many` (429).

Phone side (the token is the secret; https only, since iOS installs only from https):

| Request | |
| --- | --- |
| `GET /i/<token>` | HTML page with the install button; with `Accept: application/json`, the link's status |
| `GET /i/<token>/info` | status as JSON: title, version, build, size, expiresAt, online, icon, transfer (the phone app's card reads it) |
| `GET /i/<token>/manifest.plist` | what `itms-services` reads |
| `GET /i/<token>/app.ipa` | the app (Range supported; HEAD answers from the metadata) |
| `GET /i/<token>/icon.png` | the icon, when the desktop sent one |

Limits: 2 GiB per app, 1 MiB icon, 8 links per desktop, 60 s for the desktop to answer a range.

## Flags

- `-install-links` (default `true`): serve `/v1/shares` and `/i/…`.
- `-public-url https://host`: the https origin put in links when TLS ends at a proxy. With `-domain`,
  it defaults to `https://<domain>`. Without either, links can't be installed (plain http).

## Deployments

Run it as the systemd service `gomux-relay`, binary `/opt/gomux-relay/relay`, state in `/var/lib/gomux-relay`:

- behind a reverse proxy that ends TLS (e.g. Caddy `reverse_proxy 127.0.0.1:9876`): `-addr 127.0.0.1:9876
  -public-url https://<host> -data-dir /var/lib/gomux-relay -turn-listen :3478 -turn-public-ip <ip> -turn-host <host>`
- with its own TLS (Let's Encrypt via autocert): `-domain <host> -data-dir /var/lib/gomux-relay -turn`

TURN needs UDP 3478 and 50000–50999 open, in the cloud provider's security group too.

Redeploy:

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o relay .
scp relay root@<host>:/opt/gomux-relay/relay.new
ssh root@<host> 'mv /opt/gomux-relay/relay.new /opt/gomux-relay/relay && systemctl restart gomux-relay'
```

A restart drops every open install link; paired phones reconnect by themselves.

## 2026-11-27: GoMux naming

Module `github.com/gomux-app/gomux-relay`, share headers `X-GoMux-Device` / `X-GoMux-Key`,
TURN realm `gomux`, binary/service/data names `gomux-relay`;
gmx changed its relay key label to `gomux relay key v1|<host>` at the
same time, so a relay that registered a Mac under the old label refuses it ("desktop identity
mismatch") until its record is removed from `<data-dir>/desktop-keys.json` (stop the service, back
the file up, delete the `desktops` entry, start). Both deployments were cleared that way when this
build went out.
