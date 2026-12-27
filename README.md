# Seerr Requests for Silo

This plugin connects Silo to [Seerr](https://github.com/seerr-team/seerr),
including Jellyseerr and Overseerr-compatible servers. Seerr manages its own
Radarr and Sonarr servers.

## Choose how to run requests

Update Silo before installing this version. The server must support
`request_system.v1`. Keep **Silo (built in)** to continue using your existing
connections and rules through `request_router.v1`.

To run requests with Seerr Requests, open **Settings > Requests** and choose
**Seerr Requests** under **Run requests with**.

- To copy your existing setup, select **Import existing settings** when
  confirming the switch. Import supports one enabled Seerr connection and
  copies its media types, requester settings, server choices and compatible
  routing rules. The built-in settings and existing requests stay in place.
  Keep built-in routing if you need several Seerr instances.
- To start from scratch, enter the Seerr address and API key under **Plugin
  settings**. Choose which media types Seerr accepts and enable 4K only if
  Seerr has 4K servers. Changing the address requires the API key again.
- To attribute requests to Seerr users by email, allow Silo to share
  requester email addresses with the plugin. Import leaves email sharing off
  until you enable it. Without an email address, the plugin pauses the
  request. If Seerr cannot match or create the account, **Fail the request if
  the user can't be mapped** controls whether to stop or use the API key
  owner.

Silo enforces approvals, limits and 4K permissions. Each request is for a movie
or an entire series in one version. Clients without a version picker use
Standard. An approved request waits for a matching file in the requester's
library before showing as available. Cancelling in Silo leaves orders already
sent to Seerr in place.

## API key

Use a key from **Settings > General** in Seerr. The key owner needs permission
to place requests and approve them automatically. If you map accounts, check
their approval settings in Seerr as well. The plugin does not change
permissions on existing Seerr accounts, so check mapped users' 4K permissions
in Seerr if your Seerr server restricts 4K requests.

## How requests map

- Each requested quality becomes one Seerr request: HD → `is4k:false`, 2160p →
  `is4k:true` (skipped when `supports_4k` is off).
- `series` → Seerr `mediaType: "tv"` with `seasons: "all"`; movies use
  `mediaType: "movie"`. Media is identified by **TMDB id**.
- On a duplicate (HTTP 409), lost response, or response without an id, the
  plugin tracks an existing Seerr request id only when it matches the full
  request, including every known regular season for a series. If a series
  order is partial or unclear, Seerr Requests pauses for an administrator and
  the built-in router stops without adopting it.
- Each target follows its own tier of the Seerr media: HD reads `status`, 4K
  reads `status4k`. A 4K target keeps downloading after the HD copy is
  available.

## Choosing Seerr's Radarr and Sonarr servers

A Seerr with more than one Radarr or Sonarr server sends every request to the
server it marks as default for that tier, unless the request names another.
The connection's **Radarr and Sonarr servers** section names one per media type
and tier:

| Field | Requests it routes |
| --- | --- |
| `radarr_server_id` | HD movies |
| `radarr_4k_server_id` | 4K movies |
| `sonarr_server_id` | HD series |
| `sonarr_4k_server_id` | 4K series |

- Each select lists the servers of its kind and tier that Seerr has. **Seerr
  default** (the value `default`) keeps Seerr's own choice, as before. On a
  route, it forces Seerr's own choice for that rule.
- The plugin sends only `serverId`. Seerr applies the chosen server's own
  quality profile, root folder and tags, and its override rules still run.
- Under **Seerr Requests**, the first matching rule to choose a server for
  each version wins. **No 4K copy** turns off 4K for matching titles. If no
  rule sets a version, the plugin uses the connection's settings for it.
- The built-in editor shows all four fields on each rule. Set only the ones
  for that rule's media type. The Seerr Requests editor shows only the
  relevant fields.
- The plugin checks selected server IDs against Seerr before ordering. A
  missing server or a server for the wrong version stops the order. The
  Seerr Requests settings also check the connection and active server choices
  before saving.
- An existing request is reused only when its stored server id matches an
  explicit selection. A different or unknown destination fails with a message;
  changing a route does not move a request already submitted to Seerr.
- Seerr can reuse an id after a server is deleted. Check the connection and
  route selections whenever you replace a Radarr or Sonarr server in Seerr.
- Seerr tracks availability across servers for each quality tier. An already
  available title is not copied to another server, and requesting a partly
  requested series on another Sonarr adds only its remaining seasons there.

## Download progress

The built-in router reports the download phase, bytes left and estimated
completion time. Seerr Requests shows download progress when the total size
is known. Seerr supplies these details on the request's media (`downloadStatus`, or
`downloadStatus4k` for a 4K request). Its Download Sync job refreshes them from
the Radarr and Sonarr queues, every minute by default.

- Turn on **Enable Scan** for each Radarr and Sonarr server configured in
  Seerr. Download Sync polls only those servers, so Silo shows no progress for
  the others.
- Seerr reads only the first 10 items of each queue
  ([seerr-team/seerr#3360](https://github.com/seerr-team/seerr/issues/3360)).
  On a busy queue a download can be missing, so progress is best effort.
- A season pack counts once, although Sonarr lists it under every episode.
- While any of a request's downloads has no known size yet, the size and bytes
  left are reported as 0, so Silo shows no percentage rather than an
  overstated one.
- Seerr keeps each download's queue status but not Radarr and Sonarr's import
  state. A finished download shows as importing even when its import needs
  attention in Radarr or Sonarr.

## Build / test

```
go build ./... && go test ./...
```

## Community maintenance

This is an approved community plugin maintained in the
[`Silo-Community`](https://github.com/Silo-Community) organization. Use
[GitHub Issues](https://github.com/Silo-Community/silo-plugins-requests-seerr/issues)
for support and bug reports. Security reports should follow
[`SECURITY.md`](SECURITY.md).

The plugin consumes the published
[`silo-plugin-sdk`](https://github.com/Silo-Server/silo-plugin-sdk); CI rejects
machine-local SDK replacement directives.

## Releases

Releases are signed with GitHub artifact attestations. [CONTRIBUTING.md](CONTRIBUTING.md#release)
describes how maintainers cut a release and how to verify a downloaded binary.

## License

Licensed under AGPL-3.0. See [`LICENSE`](LICENSE).
