# Jellyfin Watch Sync for Silo

Stateless [`watch_sync_provider.v1`](https://github.com/Silo-Server/silo-plugin-sdk) adapter that exports watched and unwatched state from a Silo profile to the same Jellyfin user.

## Status

Early pilot. Version 0.1 implements:

- per-profile API-key exchange;
- Jellyfin user discovery through `GET /Users/Me`;
- exact movie and episode resolution by Jellyfin, IMDb, TMDB, or TVDB ID;
- idempotent watched and unwatched export;
- typed Silo faults for credentials, permissions, rate limits, transient failures, and rejected mappings.

It does **not** yet import watched/progress state, scrobble playback, or reuse Silo History Import records.

## Connection model

Each Silo profile supplies:

1. its HTTPS Jellyfin server URL; and
2. a personal Jellyfin access token in Silo's API-key field.

The token must identify the intended Jellyfin user. A server-wide administrative API key is not sufficient because it has no user identity. Silo validates and encrypts the resulting credential bundle; this plugin never persists credentials.

Per-connection server fields require [Silo Server PR #550](https://github.com/Silo-Server/silo-server/pull/550). Reusing the already-working History Imports server and user mappings is being designed in [Silo Server issue #584](https://github.com/Silo-Server/silo-server/issues/584).

## Safety properties

- Mutations use the authenticated user's `/UserPlayedItems/{itemId}` endpoint and never accept a target user ID.
- Media must match an exact stable provider ID. Missing and ambiguous mappings fail closed.
- `DatePlayed` is omitted intentionally: Jellyfin increments `PlayCount` whenever that parameter is supplied, which is unsafe under Silo's at-least-once event delivery.
- Redirects are not followed, preventing credential forwarding to another endpoint.
- Upstream response bodies and credentials are never included in returned errors.

## Development

Requires Go 1.26.5 or newer within the 1.26 release line.

```sh
make test
make vet
make build
```

To use Nix without installing Go globally:

```sh
nix shell nixpkgs#go --command make test
```

## Architecture

```text
Silo profile connection
  owns encrypted token, server binding, outbox, retry, reconciliation
        |
        v
this plugin
  validates identity, resolves exact media, translates desired state
        |
        v
Jellyfin user API
  owns remote watched state
```

The credential bundle contains a schema version, normalized server URL, and immutable Jellyfin user subject. This provides a migration seam for replacing duplicated connection data with an opaque History Import reference later.

## License

MIT
