# Xtream for Silo

IPTV, movies, series and provider Catch-up in the ATTMonk Silo fork. Built with
Silo Plugin SDK v0.38.0. Support belongs in this ATTMonk repository; upstream
Silo does not support this integration. Dispatcharr and DVR are outside scope.

## Sources and accounts

Add providers in **XC Admin → Sources**. Xtream Codes uses a base URL, username
and password for Live TV, guide, VOD, series and provider-supported Catch-up.
M3U/XMLTV uses playlist and guide URLs for Live TV only.

An optional alternate XMLTV feed can **Fill missing** schedule gaps or
**Prefer alternate** for matched channels. Exact guide IDs take precedence over
unique normalized names; ambiguous names stay unmatched. Plain/gzip feeds are
supported, and failures retain the provider guide.

Each provider has one primary catalog account and optional compatible playback
sub-accounts. New sessions choose the least-used available account and keep it
until stop/expiry. Failed accounts cool down; a full pool returns 409. Each
multiview tile reserves a connection. Counts cover this plugin's sessions only.

Source refreshes read account expiry, `max_connections` and `active_cons` once
per enabled account and show them in Sources. Expiry within seven days is flagged.
A configured stream limit wins; **0 uses the provider's reported limit**, rather
than the older unlimited behavior. Refresh never changes an explicit limit.
Multiview uses the sum of known enabled-account limits; an unknown limit keeps
the usual tile cap. Accounts and their credentials remain separately scoped.

## Per-user providers

**XC Admin → Organization → Users add their own providers** switches from shared
sources to private sources per Silo user; it defaults off. Users manage their
own provider and refresh under Settings → My providers. A user without sources
gets no channels; the admin's catalog is never a fallback. The admin's personal
lineup is also separate from the shared administration view.

Host-stamped identity selects each user's source registry, catalog, guide and
jobs. Scheduled refreshes isolate user failures. Private provider requests reject
loopback, private, link-local and multicast destinations after DNS resolution;
they cannot access Silo's LAN. Shared administrator-configured hosts may use LAN
addresses. All requests use guarded HTTP/HTTPS clients and bounded redirects.

Credentials are AES-256-GCM sealed in `users/<id>/sources.sealed` with a 0600 key
at `users/.sources.key`. Password responses expose only `passwordConfigured`.
Back up the key and sealed registries together. The host must decrypt them to
play, so root on the host can access them. `livetv/v1/info` advertises
`perUserLineup` so host caches remain isolated.

## Playback and limits

Managed live, Catch-up, movie and episode playback uses the authenticated
ATTMonk loopback relay. Catalog responses omit provider URLs/credentials;
HLS playlists, keys and segments remain on Silo's origin. Sessions are owned by
the authenticated user/profile. Stop releases source and encoder reservations;
abandoned shared live leases expire after 75 seconds.

Movies/episodes use seekable **file** sessions and forward Range requests through
the guarded source client. Titles must belong to the viewer's catalog. Status
polls renew the lease while paused; data transfer renews it while streaming.
A provider-served HLS playlist cannot play as a file. Catch-up holds the same
kind of account reservation as live playback.

Legacy direct stream routes relay credentialed HLS, may redirect a URL without
credentials, and otherwise return `stream_requires_relay` (422) without Location.
HLS assets stream without buffering the full response; playlists are capped at
2 MiB. Range and provider-busy failures retain safe range/retry hints.
The old `allowDirectProviderURLs` and `directURLBannerPending` settings are
ignored and removed on the next save.

Explicit **Station alternatives** combine equivalent feeds for startup fallback;
channel names never imply equivalence. Interrupted streams require restarting.
Compatible playback needs host FFmpeg and `/dev/dri/renderD128`; it produces
H.264/AAC HLS up to 1080p/30 fps. Two GPU encoding slots are shared with Dispatcharr
and HDHomeRun. Decoding/scaling use the CPU; no software encoder fallback exists.
Optional Live Rewind uses administrator-set disk/window/free-space limits and
viewer-owned buffers. VOD and provider Catch-up remain separate from rewind.

## Refreshes and guide storage

The plugin asks the host to keep it running for sessions and loopback streams.
This requires a host that honors SDK `stay_running`; it does not enable crash
supervision or automatic startup.

Silo owns scheduled-task cadence. Refresh calls finish with the actual result;
manual, channel-only and guide-only work share one coordinator. XMLTV parsing is
incremental and capped at 256 MiB. Failed feeds or a drop below half of the
previous still-current programme count/channel coverage retain the last guide
and report `status.epgWarning`. Source changes accept the new guide.

Each private catalog uses `catalog-snapshot.sqlite` with WAL on a local
filesystem. Metadata and guide replacement commit together; health-only updates
leave programme rows alone. Legacy JSON snapshots import in the background and
remain as rollback copies. Cache read failures return 503. User catalogs and
sports overlays live beside their own sealed registries.

`GET /dispatcharr/api/guide` returns `{"programs":[...]}` ordered by start time
and programme ID. Query parameters:

| Query | Meaning |
| --- | --- |
| `channel_id`, `channel_ids` | One ID or comma-separated IDs; merged, maximum 2,000 |
| `start`, `end` | Unix seconds; overlap `[start,end)`; either bound may be omitted |

No filters exports the full guide. Invalid bounds, excessive channel counts or
`start >= end` return 400. A programme without an end matches by its start time.

## Sports and host extensions

Sports preparation caches guide matching and keeps the last available data on
slow schedule responses. Optional generated sports blocks fill gaps around
provider EPG with marked pregame/game/postgame estimates. Manual event links
resolve ambiguity and never roll forward after expiry. Private users have
separate `sports-guide.sqlite` overlays.

Game companion provides covered box scores, statistics and play-by-play.
Profile/channel delays hold scores for up to five minutes; Sync clock calibrates
from visible game time. Hide scores and delayed playback also suppress fresh
related cards. Opt-in Game moments stay quiet while hidden, paused or rewound.

Game switching defaults Off. Suggestions require a confident channel match;
automatic switching gives five seconds' notice. Cancel snoozes two minutes,
Stay here locks the channel, and manual changes pause suggestions for 90 seconds.
Practice simulates the controls without tuning or saving preferences. Player
follows use ESPN IDs and recent team observations. Sports splits support two/four
tiles and eight saved layouts per profile, within source/network limits.

Admin source settings and force refresh require the host-authenticated admin
role; UI visibility does not grant access. Optional host calendar premiere
shortcuts/reminders use expected metadata airtimes, not confirmed regional EPG.
They need the ATTMonk premiere extension; ordinary Live TV does not.

## Development and releases

```sh
./scripts/verify-release.sh
go build ./...
go run . manifest
```

CI builds Linux amd64/arm64 and macOS arm64 packages. A `feat`/`fix` push to `main`
automatically releases through the `attmonk-ci` GitHub App and updates the catalog.
Shared publication instructions are in ATTMonk catalog's `RELEASING.md`.
