# Silo Requests: Seerr

Send Silo requests for movies, series or selected seasons to
[Seerr](https://github.com/seerr-team/seerr). Seerr manages its own
Radarr and Sonarr services. The plugin uses the Seerr API also used by
Jellyseerr and Overseerr.

## Connection and approval

Add the Seerr base URL and API key in Silo. The plugin checks the API
account through `GET /api/v1/auth/me`. Use an account with permission to
make requests for the configured versions. Seerr can require its own
approval after Silo approves a request. Silo shows **Awaiting approval**
while that order is pending.

Choose who owns each request.

- **Admin user (API key owner)** is the default. The plugin verifies this
  account when planning and again before sending an order.
- **Map to Silo users** looks up the requester's email on this Seerr
  connection. The API account needs permission to manage users and make
  requests on their behalf. If a match is missing, the plugin can ask Seerr
  to create a local account. This can send the requester an email. Seerr
  3.5 requires email delivery for this signup. You can create accounts in
  Seerr ahead of time if email delivery is off.
- Enable **Fail the request if the user can't be mapped** to require a
  match. Otherwise the plugin can fall back to the API key owner.
- `auto_approve` asks for automatic approval permissions when creating a
  mapped account. Seerr 3.5 applies its own default permissions to new
  accounts and uses the authenticated caller's permissions to decide
  approval. The plugin never edits an existing user's permissions.

## Versions and seasons

The plugin supports `request_router.v1` and revision 1 of the SDK's request
fulfillment service. With `results.v1` the connection offers Standard
(`standard`, known height below 2160). Enable **This Seerr handles 4K
requests** (`supports_4k`) to also offer 4K (`uhd`, height 2160). Configure
the corresponding Radarr or Sonarr services in Seerr first. Both versions
can be requested independently. Silo controls access, review and which
defaults it orders. It verifies the files in its own library.

Orders use TMDB IDs. Movies use `mediaType: "movie"` and series use
`mediaType: "tv"`. For TV, the plugin sends the selected season numbers
or `"all"` for a whole series. Seerr excludes Specials and empty seasons
from `"all"`. If a host explicitly requests Specials as season 0, Seerr
must allow them. Current Silo API v2 accepts positive season numbers.
If Seerr accepts only part of a planned selection, the order stays
unconfirmed. Progress for named seasons excludes unrelated downloads.

## Choosing downstream servers

| Connection or route field | Seerr destination |
| --- | --- |
| `radarr_server_id` | Standard movies |
| `radarr_4k_server_id` | 4K movies |
| `sonarr_server_id` | Standard series |
| `sonarr_4k_server_id` | 4K series |

**Seerr default** lets Seerr choose its default for that version. An
explicit server ID, including zero, must exist and serve that version.
Check the stored selections after replacing a server in Seerr because
Seerr can reuse IDs.

Silo routes can override the connection settings. An administrator can
also let requesters or approvers choose a quality profile or library folder.
The plugin resolves the actual server before offering its choices and
checks the selection before submission. A changed default cannot move a
profile selection to another server. When available, Sonarr's anime profile
and directory supply the initial choices for an anime series. Requesters
see numbered folders. Seerr applies its own settings for omitted fields.

## Recovery and upgrades

Planning makes no changes to Seerr. For negotiated mapped orders the
plugin saves the effective Seerr user ID and operation reference in Silo's
private, versioned plugin state before submitting the media request. It
keeps the original account across restarts, retries and email changes.
Preserve the installation's state when upgrading. If state is missing or
full, the plugin cannot safely establish a new claim or verify a lost
mapping. It never evicts another request to make room.

A duplicate movie (HTTP 409) or Seerr's TV reply “No seasons available to
request” can reuse a single matching order. Recovery checks the original
account, title, version, server and any selected profile, folder and
seasons. A lost reply or ambiguous match requires confirmation. Status
checks never create a user or place another request. An administrator can
retry a rejected order in Silo after checking its destination.

Older hosts continue to use `Fulfill` and `CheckStatus`. A stored request
from the original planner can still be checked by its Seerr ID if it
includes a newly announced season alongside those already airing.

## Download progress

While a request is queued or downloading, the plugin reports how far its
downloads are: a phase, the bytes left, and the estimated completion time.
Seerr supplies them on the request's media (`downloadStatus`, or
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
