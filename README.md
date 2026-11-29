# Xtream for Silo

> **Independent ATTMonk plugin — unsupported by Silo Server.**
> Silo Server does not support this Dispatcharr, IPTV/Live TV, or HDHomeRun integration.
> Do not discuss it or request support on Silo Server’s official servers, forums,
> issue trackers, or other platforms. Use this ATTMonk repository’s issues instead.

Maintained by [ATTMonk](https://github.com/attmonk).

Standalone Silo IPTV plugin with Xtream Codes as the primary source and
M3U/XMLTV as a reduced-feature secondary source.

## Features

- Live TV channel browsing, guide, search, favorites, and in-plugin playback
- Xtream VOD, series details, and episode playback
- Provider-supported Catch-up replay for eligible guide programs
- Four-tile Multiview with one active audio tile
- Manual, startup, and host-scheduled catalog refreshes
- Optional per-source alternate XMLTV EPG with fill-missing and prefer-alternate policies
- Per-provider playback credential pools with sticky session leasing and configurable account limits
- M3U/XMLTV Live TV and guide support

## Source modes

### Xtream Codes

Configure provider accounts in **XC Admin → Sources**. This mode supports the
full catalog: Live TV, guide, VOD, series, episodes, and provider Catch-up.

Each source can optionally use an alternate XMLTV EPG URL. **Fill missing**
keeps overlapping Xtream guide rows and fills actual schedule gaps;
**Prefer alternate** replaces guide rows only for channels matched by the
alternate feed. Matching uses exact guide IDs first and unique normalized
channel names second. Ambiguous names remain unmatched, `.xml.gz` feeds are
supported, and a failed alternate feed leaves the provider guide intact.

### M3U/XMLTV

Configure an M3U playlist URL and XMLTV guide URL. This mode supports Live TV,
guide browsing, and playback only. VOD, series, episodes, and Catch-up are not
advertised.

## Playback and privacy

The app serves catalog data without provider URLs or credentials, and every stream type is relayed: live channels, catch-up, movies and episodes all play through the ATTMonk Server's private relay, so no provider URL, username or password ever reaches the browser. There is no setting that turns this off. Browser media routes are authenticated and bound to the Silo user/profile; nested HLS playlists, keys, and segments stay on Silo's origin.

- **Guarded source fetches.** Only HTTP/HTTPS is allowed, with dial-time address checks, bounded redirects, and no environment proxies. Explicit administrator-configured source hosts may be LAN addresses. Per-user sources retain the public-address-only policy.
- **Compatible playback.** One codec failure can trigger GPU conversion to H.264/AAC HLS; a manual player option is also available. It requires host FFmpeg and `/dev/dri/renderD128`, caps output at 1080p/30 fps, and shares two GPU encoder slots with Dispatcharr and HDHomeRun. Decoding and scaling use the CPU. There is no software encoder fallback.
- **Live Rewind.** The admin enable switch, disk budget, free-space reserve, window, and buffer-count settings govern a temporary viewer-owned cache. Supported H.264 MPEG-TS is copied into segments; incompatible rewind inputs can use a GPU history. VOD and provider Catch-up remain separate.
- **Station alternatives.** Map equivalent channel IDs to the same station key in admin settings. Priority selects the preferred feed; startup can try another available account or explicitly mapped source before bytes are sent. Failed accounts cool down briefly. There is no seamless midstream switching.
- **Catch-up.** Replays start a media session through the same private relay as embedded live playback. Each replay holds a provider account lease like a live channel, and the legacy catch-up route answers `stream_requires_relay` (422) instead of redirecting.
- **Movies and series.** A movie or episode starts a seekable file session (`mode: "file"`) through the same relay. The plugin builds the provider URL server-side from a leased playback account and forwards the player's `Range` requests, so seeking works and the browser only sees a relay path. The session keeps its lease while the player polls its status (also while paused) and releases it when playback stops or the lease lapses. A full account is skipped, a fully used pool returns 409, and a failed account is cooled down. The title must be in the viewer's own catalog, so with per-user providers a user can only play titles from their own sources. A title the provider serves as an HLS playlist cannot play as a file.
- **Direct stream requests.** A direct `GET` of `/stream?channel_id=`, `/vod/stream`, `/episode/stream` or `/catchup/stream` relays credentialed HLS, redirects a URL that carries no credentials, and answers `stream_requires_relay` (422) for anything else, with no `Location` header.
- **Retired setting.** Older versions had an admin setting, `allowDirectProviderURLs`, that let the browser receive credentialed provider URLs, and a one-time upgrade banner for it. Both are gone. An old settings file that still has `allowDirectProviderURLs` or `directURLBannerPending` loads normally and the keys are dropped the next time settings are saved.

Shared playback uses SDK v0.36.0. Leaving playback releases the source and encoder; abandoned shared leases expire after 75 seconds. A browser watch reservation is adopted once, so starting its managed relay does not consume a second provider connection.

Each provider keeps one primary account for catalog and guide refreshes. XC
Admin can add compatible sub-accounts for playback and set the provider-issued
stream limit for each account. A watch session stays on one account, the
least-used available account is selected for new playback, and the lease is
released when playback stops or its heartbeat expires. Each Multiview tile
uses one lease. These counters cover Xtream for Silo sessions only; they cannot see
connections created outside this plugin.

**Provider account info.** Each refresh reads an account's expiry date,
`max_connections` and `active_cons` from the provider's login response
(`player_api.php` with no action), one request per enabled account. They are
kept as sync state, apart from the sealed credentials, and shown on the Sources
tab. An account that expires within 7 days is flagged and an expired one is
marked expired. An account's stream limit is the value you set; while it is 0
the provider's `max_connections` applies, and the account row says which one is
in effect. A sync never changes a limit you set. This changes earlier behaviour,
where 0 meant unlimited: an account the provider reports as one connection now
plays one stream at a time, so a second tab or device waits until the first
stops. Set a limit to override the provider's value. Multiview holds its tile count
to the sum of those limits over enabled accounts, and keeps its usual limit
while any enabled account has no known limit. With per-user providers each
user's accounts get their own info, in their own sealed file, and no user sees
another's or the admin's.

## Guide refreshes

- Sports preparation reuses an indexed guide cache, returns within the route deadline, and refreshes slow guide fallbacks in the background.

- XMLTV guides (M3U/XMLTV guide URL, Xtream `xmltv.php`, and alternate EPG
  feeds, plain or gzip) are decoded incrementally from the response body,
  capped at 256 MiB, instead of being buffered in full.
- The last known good guide is kept when a refresh fails, and also when a
  refresh returns less than half of the previous still-current program count
  or channel coverage; that is treated as an upstream glitch and
  `status.epgWarning` explains why. Source-mode or source-configuration
  changes always accept the new guide.

## User identity and admin-only actions

The Silo host's plugin HTTP proxy forwards only an allowlist of client headers
(`accept`, `accept-language`, `content-type`, `if-none-match`,
`if-modified-since`, `range`, `user-agent`, `origin`, `referer`) and stamps its
own identity headers on authenticated requests: `X-Silo-User-Id`,
`X-Silo-User-Role` (`admin` or `user`), `X-Silo-User-Name`, and
`X-Silo-Profile-Name`. A browser cannot inject or override them, so the plugin
trusts `X-Silo-User-Role` for authorization.

- `POST /dispatcharr/api/refresh` (force refresh) and
  `POST /dispatcharr/api/refresh-channels` are declared `"access": "admin"` in
  the manifest and are also enforced in the handlers, which return
  `403 {"ok":false,"error":"admin_required",...}` for non-admins.
- XC Admin settings and source management already require the admin role.
- `GET /dispatcharr/api/app` includes `"isAdmin": true|false` so the UI can
  hide admin-only controls.
- Outside per-user providers (below), the plugin does not key server-side
  state by `X-Silo-User-Id`; per-user preferences remain browser-managed
  through Silo's user config API.

## Per-user providers

XC Admin → Organization → **Users add their own providers** switches XC from
one shared source registry to a private registry per Silo user. It is off by
default.

- Each user adds their own Xtream Codes server and credentials under
  Settings → My providers (`/dispatcharr/api/my-sources`, `my-refresh`) and
  gets their own catalog, guide, snapshot, and refresh jobs. A user without a
  provider gets no channels; the admin's sources are never a fallback.
- Requests are routed by the host-stamped `X-Silo-User-Id`. XC Admin and its
  APIs stay on the shared server, which never opens a user's registry, so an
  admin cannot list or use anyone's provider. An admin's own Live TV is a
  separate user like any other.
- Passwords are write-only: responses carry `passwordConfigured` only. Each
  registry is stored AES-256-GCM sealed at `users/<id>/sources.sealed` under
  the plugin state directory, with the key in `users/.sources.key` (0600).
  This keeps credentials out of anything XC serves or logs; it cannot hide
  them from someone with root on the host, because XC must decrypt them to
  open a stream.
- Every request made for a user's provider (catalog, XMLTV, connection tests,
  HLS relay, images) uses a restricted HTTP client that refuses loopback,
  private, link-local, and multicast addresses after DNS resolution, so a user
  cannot reach the server's LAN through XC.
- `livetv/v1/info` reports `"perUserLineup": true`, telling Silo's Jellyfin
  bridge not to share cached lineups or guides between users.
- Scheduled refreshes run once per user with saved providers; one user's
  failing provider does not stop the others.

## Guide API

`GET /dispatcharr/api/guide` returns `{"programs":[...]}` ordered by start time, then program ID.
Schedules are persisted in an indexed local SQLite database. Channel/time
filters read only the requested window. Optional query parameters:

| Parameter | Meaning |
| --- | --- |
| `channel_id` | Single channel ID (legacy). |
| `channel_ids` | Comma-separated channel IDs; merged with `channel_id`. Max 2000. |
| `start` | Unix seconds. With `end`, returns programs overlapping `[start, end)`. |
| `end` | Unix seconds. Either bound may be omitted to leave that side open. |

With no parameters the full guide is returned (backward compatible). A program
without an end time matches when its start lies inside the window. Invalid
numbers, more than 2000 channels, or `start >= end` return `400`.

### Local guide storage

The private catalog directory contains `catalog-snapshot.sqlite`. The database
uses WAL mode and must be on a local filesystem. Each refresh commits the
lineup metadata and programme replacement together. Readers continue using
the last committed guide while the import runs. Health-only updates do not
rewrite programme rows.

Existing `catalog-snapshot.json` files are served while a background import
migrates them. The JSON file is retained as a rollback copy; after migration,
SQLite takes precedence and the JSON copy is no longer updated. Startup reads
catalog metadata without deserializing the complete schedule. Normal guide
requests fetch channel/time windows; the unfiltered full-guide export remains
available. A cache read failure returns `503`, rather than an empty successful
guide. Sports preparation keeps its derived matching index in memory.

Each account keeps its own database beside its existing sealed source registry;
lineups and guide rows are not shared between accounts.

## Out of scope

- DVR and recording management
- Dispatcharr integration and Dispatcharr-specific sports/event features
- Plugin-owned databases, migrations, or persisted catalog tables

## Optional web premiere shortcuts

The ATTMonk Server premiere extension can show a channel shortcut on a series,
episode, or calendar card while a new episode is expected to premiere. Open
**Calendar → Premiere reminders** to map a broadcaster to channels in your
current profile. Series details also allow a show-specific override. One channel
opens directly; multiple mapped feeds open a chooser.

The server sends one reminder per episode/profile for eligible favorites,
watchlist shows, and series with a completed episode. Existing notification
preferences, series mutes, library access, and profile channel selections apply.
The default shortcut window is 60 minutes, configurable from 15 to 240 minutes.

Timing comes from the catalog's original episode date, series airtime, and
timezone. Date-only metadata cannot produce a timed shortcut. This is an expected
premiere: it does not confirm what a selected feed is actually showing. EPG
refresh intervals and DVR enablement do not drive these reminders. Different
regional feeds can air the episode at different times.

**Older-server compatibility:** the plugin still works without this server
extension. `watchPath` is an optional field on the existing `livetv/v1` channel
response; older hosts ignore it. Existing channel IDs, guide, stream resolution,
favorites, provider configuration, and playback routes keep their contracts.
Only the library/calendar shortcut and reminder need a server advertising
`GET /api/v2/premieres/capabilities`. The plugin does not call that endpoint or
create reminder tables itself. These new controls are web-only; native clients
are unchanged.

XC remains independent of Dispatcharr and provides no DVR or recording management.


## Build and test

```bash
go test ./...
go vet ./...
./scripts/verify-release.sh
```

Tagged `v*` releases build Linux amd64/arm64 and Darwin arm64 artifacts in
GitHub Actions. Catalog publication to `attmonk/silo-plugins` is a manual,
checksum-verified step after a real release.

## Generated sports guide

In Admin settings, Sports guide can fill missing EPG coverage from the existing
Sportarr/ESPN schedule providers. Generation runs in the background and creates
one hour of pregame, an estimated game window, and one hour of postgame coverage.
Provider listings always take precedence; generated blocks are clipped around
them. The guide endpoints include a `generated` object with schedule source,
event identity, phase, match evidence, and estimated timing. No upstream channel
names or guide records are rewritten.

Automatic matchup matching requires a league context, a matchup separator, and
both named competitors. Multiple matching fixtures are left unresolved unless
an ISO date in the channel name identifies one game. Group hints can select a
league and choose two-competitor or conservative full-title tournament/session
matching. Manual event links resolve ambiguous channels or disable automatic
filling for a channel; an expired or missing linked event never rolls forward
to a different game. Links and hints are saved with the other admin settings.

The private `sports-guide.sqlite` cache sits beside `catalog-snapshot.sqlite`.
It survives restarts independently of provider EPG, preserves its last committed
data when schedule refresh fails, and scopes entries to source configuration
and policy. Renamed channels and entries older than 24 hours are excluded until
regenerated. Generation never reads this overlay as EPG evidence. Admin controls use the installation's lineup.

With per-user providers, each account has a separate generated guide cache.
Admin controls use the shared lineup and do not enumerate users' private channels.

## Game companion

Enable **Sports-first player** and launch a matched channel from Sports to use
its compact score overlay and collapsible Game companion. The companion has
Box score, Statistics and Play-by-play views, with team filters for player and
team statistics. Available data depends on ESPN's coverage of that game.

The Channel delay selector holds scores and statistics for up to five minutes
and saves an override for that channel in the active Silo profile. Choose
**Profile default** to remove an override; **Live** explicitly selects zero delay.
Changing one channel leaves other channels and profiles unchanged. A new delay first builds a buffer and
withholds scores; related game cards also hide their fresh scores. The delay
uses a monotonic browser clock and a bounded in-memory history. Reloading or
changing games rebuilds that buffer. Hide scores continues to hide the companion
statistics as well. Temporary feed failures retain the last available snapshot
and show delayed updates.

### Suggested game switching and practice

Game switching is **Off** by default. In Game companion, choose **Suggest only**
to get a Watch now action for a followed live game, or **Switch after countdown**
to tune after five seconds of visible notice. Cancel snoozes suggestions for two
minutes. **Stay here** locks the current channel until you unlock it or manually
choose another; manual channel changes get a 90-second break from suggestions.
An already-followed live game stays selected.

Suggestions require a fresh prepared schedule and a confident playable channel.
Automatic switching pauses when the tab is hidden or the video is paused,
buffering, or rewound. It also waits for a configured statistics delay to warm
up, and never uses a fresh final flag to cut off a delayed game's ending.

Choose **Practice** from Sports or Game companion to try simulated games,
countdowns, cancellation, and locks without a live event. The clearly labeled
sandbox uses the same decision engine, opens no real channels, and saves no
preferences. **Next scenario** starts a new situation; **Restart** resets it.

Channel delay can be calibrated with Sync clock using period/clock observations. Game moments are opt-in and use mature delayed scoring, injury and final updates; hidden, paused or rewound playback suppresses announcements. Smart switching weighs personal follows and provider rankings while preserving notice, locks and delayed endings.

Follow players from a game’s box score; My Sports lists them separately. Follows use ESPN athlete IDs and are scoped to the Silo profile. Game suggestions use only a team observed in the last 24 hours, rather than assuming an old roster is current. Fantasy roster imports remain optional future integrations.

Sports splits use the current prepared schedule and confident authorized channels. Choose two or four channels, save up to eight named splits per Silo profile, or open an explicit split suggestion from the player. Saving or changing the layout keeps existing video elements running. Save-data/slow-network limits apply; Xtream also exposes configured per-source account capacities and still reserves each stream through its server account pool. Dispatcharr does not publish an upstream connection quota, so its service remains responsible for enforcing that quota.
