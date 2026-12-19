# doorbell

Agent that forwards event clips from Google Nest or Ring doorbells and
cameras to Kerberos Vault or Kerberos Hub, and serves Hub's live view for
them.

Where the Kerberos Agent records an RTSP stream itself, this agent takes the
clips Google already recorded for each event (doorbell press, person, motion)
and uploads them, so they show up in Hub like any other recording. It works
the same way as [dashcam](https://github.com/uug-ai/dashcam): download the
finished clips, then forward them.

> **Unofficial.** Google has no public API for Nest event clips. The agent
> signs in like the Google Home app and uses the endpoints the Google Home web
> app uses, as community projects such as
> [google-nest-telegram-sync](https://github.com/TamirMa/google-nest-telegram-sync)
> and Home Assistant's Google Home integration do. Google can change or block
> them at any time, so treat this integration as best effort.

## Camera providers

The camera vendor is a plug-in, picked with `DOORBELL_PROVIDER`:

| Provider | `DOORBELL_PROVIDER` | Sign in | Event clips | Live view |
|---|---|---|---|---|
| Google Nest | `nest` (default) | `doorbell login` (master token) | yes | with a Device Access project (`doorbell sdm-login`) |
| Ring | `ring` | `doorbell ring-login` (refresh token) | yes, with a Ring Protect plan | yes |

Everything else (Hub device keys, uploads, checkpoint, heartbeats, Hub live
view and its record button) is shared. A provider implements
`provider.Provider` in `internal/provider` (cameras, events, clip download)
and, for live view, `provider.LiveProvider`, which opens a camera's WebRTC
stream (`live.Opener`). The relay to Hub viewers, the recording and the
battery backoff work the same for every provider. The sections below describe
the Nest provider; see [Ring](#ring) for Ring.

## How it works

- **Google account.** The agent signs in with a Google master token
  (`aas_...`), obtained once with `doorbell login` from an app password. It
  exchanges the master token for short-lived access tokens, as the Google
  Home Android app does. The master token gives access to the whole Google
  account: keep it secret like a password.
- **Cameras.** The camera list comes from the account's home graph (the
  devices the Google Home app shows); every Nest camera and doorbell is
  picked up and read again every hour. With one camera it becomes the Hub
  device `AGENT_KEY`; with several, `AGENT_KEY-<camera name>`, unless
  `DOORBELL_CAMERAS` maps them (a mapped camera's key is also its name in
  Hub; others show the Google Home name).
- **Events.** Every minute the agent lists each camera's events of the last
  3 hours (`DOORBELL_LOOKBACK`). That is all Google keeps without a
  subscription; with Nest Aware or Google Home Premium a longer lookback
  catches up after downtime. An event is forwarded once it ended 30 seconds
  ago (a running event keeps growing).
- **Clips.** The clip of each event is downloaded as an MP4 at full quality and
  remuxed (no re-encoding) into a fragmented, video-only MP4, the layout Vault
  and the Hub player expect. Clips are named like agent recordings:
  `<unix ms>-<device key>.mp4`, the event's start time.
- **Only new events.** `data/checkpoint.json` records the forwarded events per
  target (Vault directory, Hub, or local disk); on the first run for a target,
  events older than `DOORBELL_BACKLOG` are skipped. Before downloading, the
  agent asks Vault which clips it already has (`POST /storage/exists`).
- **Heartbeats.** While Google answers, the agent sends the Kerberos Agent
  heartbeat for every camera, so they show up in Hub and are online.
- **Uploads like the agent.** tus to `/storage/tus/` first, the legacy POST for
  servers without tus. `AGENT_CLOUD=kstorage` uploads straight to Vault,
  `kerberoshub` through Hub (a 429 pauses uploads until `Retry-After`).

## Run

```sh
cp .env.example .env.local
# Create an app password at https://myaccount.google.com/apppasswords
# (needs 2-step verification), then:
go run ./cmd/doorbell login >> .env.local    # asks for the email and app password
# fill in AGENT_KEY and a target in .env.local
set -a; . ./.env.local; set +a
go run ./cmd/doorbell list    # cameras, their recent events and what would be forwarded
go run ./cmd/doorbell run     # forward new event clips
```

`login` uses the app password once and stores nothing; the app password can be
deleted afterwards, the master token stays valid until the account password
changes or the device is removed from the account.

Without `AGENT_CLOUD` the agent only downloads and remuxes into
`data/recordings`. All settings are documented in [.env.example](.env.example);
Hub and Vault use the Kerberos Agent's `AGENT_*` names.

## Docker

`ghcr.io/uug-ai/doorbell` is a hardened image: a static binary on scratch,
running as 65532 with a read-only root. Its state (checkpoint, downloads,
upload resume state) is in `/data`, so mount a volume there:

```sh
docker run -d --name doorbell --restart unless-stopped --read-only \
  -v doorbell-data:/data --env-file .env.local ghcr.io/uug-ai/doorbell:<version>
```

It only needs outbound HTTPS to Google and to Vault or Hub; it does not need
to be on the doorbell's network.

## CI and releases

- **Check** (`.github/workflows/check.yml`, every push and pull request):
  `gofmt`, `go vet`, race tests, then the image for amd64 and arm64. The
  image build runs its own test stage (tests and `govulncheck`), then
  `image/smoke-test.sh` runs the hardened container offline: `version`
  works, unknown arguments exit 2, a missing configuration exits 1, and with
  Google out of reach the agent keeps running, writes its checkpoint to
  `/data`, and never logs the master token, the Vault secret or the Hub
  private key.
- **Bump release** (`.github/workflows/release-bump.yml`, run by hand):
  cuts the next version, then builds, hardens, signs and publishes
  `ghcr.io/uug-ai/doorbell` for amd64 and arm64 through uug-ai/workflows
  (profile `standalone`).

## Google endpoints

| Request | Use |
|---|---|
| `POST android.clients.google.com/auth` | master token → access token (scopes `nest-account` and `OAuthLogin`); `login`: app password → master token |
| gRPC `googlehomefoyer-pa.googleapis.com` `StructuresService/GetHomeGraph` | the account's devices: Nest ID, name, model, traits |
| `GET nest-camera-frontend.googleapis.com/dashmanifest/namespace/nest-phoenix-prod/device/<id>` | events in a time range, as a DASH manifest (one `Period` per event: `programDateTime`, `duration`) |
| `GET nest-camera-frontend.googleapis.com/mp4clip/namespace/nest-phoenix-prod/device/<id>` | the MP4 of a time range (`start_time`, `end_time` in Unix ms) |

## Live view (in progress)

Live view uses Google's official Smart Device Management (SDM) API, because
only SDM can open a live stream (WebRTC for battery doorbells and newer
cameras). It needs a [Device Access](https://console.nest.google.com/device-access)
project with an OAuth client (`https://www.google.com` as an authorized
redirect URI; consent screen *In production*, or the sign-in expires after 7
days). Sign in once:

```sh
go run ./cmd/doorbell sdm-login >> .env.local
```

It asks for the project ID, client ID and client secret, prints a consent
link, and takes the address Google redirects to. Then check the Google side:

```sh
set -a; . ./.env.local; set +a
go run ./cmd/doorbell live-test "Front door"   # saves 20 s of H.264 to data/live/
```

The agent sends Google an offer in the shape it requires (audio, video, data
channel; all candidates), receives H.264 and Opus with Pion, and extends the
stream before its five minutes run out.

With `AGENT_MQTT_URI` and `AGENT_HUB_KEY` also set, `run` serves Hub's live
view like the Kerberos Agent: Hub's viewer publishes `request-hd-stream` (its
offer) and `receive-hd-candidates` on `kerberos/agent/<hub key>`; the agent
answers with `receive-hd-answer` and its candidates on `kerberos/hub/<hub
key>`, hidden with the Hub private key. Each camera has one Google stream,
opened by the first viewer and shared by all; the RTP packets are passed on
unchanged, keyframe requests go back to the camera, and the stream stops 20 s
after the last viewer leaves. Hub shows it in HD mode (WebRTC); SD mode
(snapshots) is not served.

Battery doorbells are treated with care, because every stream wakes the
camera. Google refuses to extend their streams, so the agent learns this from
the first refusal, stops asking, and lets the stream end after its five
minutes; it then drops the viewers rather than open a new stream (only a
running recording reopens it). Their stream stops 3 s after the last viewer
leaves instead of 20 s. When Google answers that a camera is not available
for streaming, or rate limits it (429), the agent leaves that camera alone
for a minute, doubling up to 10 minutes while it keeps refusing; viewers that
ask in the meantime are declined at once, without a call to Google.

The live view's record button works too, like the Kerberos Agent's manual
recording. Hub's viewer publishes `record` (start, a keep-alive every 15 s,
stop); the agent keeps the camera's Google stream open for it, with or
without viewers, writes the H.264 packets to a fragmented, video-only MP4 in
`data/recordings/`, and answers `recording` (true/false) so the viewer shows
the REC badge. A recording starts at the camera's next keyframe; after a lost
packet it skips to the next keyframe rather than store a broken picture. It
stops when the viewer stops it, 45 s after the viewer's last keep-alive (page
closed), after 5 minutes, or when no picture arrives within 45 s. The file,
named `<unix ms>-<device key>.mp4` after its first frame, is then uploaded
like an event clip, with retries; what cannot be uploaded stays on disk.

| Request | Use |
|---|---|
| `nestservices.google.com/partnerconnections/<project>/auth` | one-time consent → authorization code |
| `POST oauth2.googleapis.com/token` | code → refresh token; refresh token → access token |
| `GET smartdevicemanagement.googleapis.com/v1/enterprises/<project>/devices` | cameras and their live stream protocols |
| `POST .../devices/<id>:executeCommand` | `GenerateWebRtcStream`, `ExtendWebRtcStream`, `StopWebRtcStream` |

## Ring

Ring has no public API for its own customers either. The Ring provider
speaks the API the Ring app uses, as reverse engineered by
[ring-client-api](https://github.com/dgreif/ring) and
[go2rtc](https://github.com/AlexxIT/go2rtc) (`pkg/ring`). Ring can change or
block it at any time.

```sh
go run ./cmd/doorbell ring-login >> .env.local   # email, password, then the 2FA code Ring sends
echo DOORBELL_PROVIDER=ring >> .env.local
set -a; . ./.env.local; set +a
go run ./cmd/doorbell list
go run ./cmd/doorbell live-test "Front Door"
```

- **Sign-in.** `ring-login` signs in once with the Ring account's email,
  password and two-factor code, and prints `RING_REFRESH_TOKEN` (a token from
  ring-client-api or go2rtc works too). Ring replaces the refresh token every
  time it is used and the old one soon stops working, so the agent saves the
  newest one in `data/ring-token.json` and uses it from then on; a new
  `RING_REFRESH_TOKEN` in the environment wins over it. Give each agent its
  own sign-in: two agents on one token log each other out.
- **Cameras.** Every doorbell and camera of the account, also the ones shared
  with it (`clients_api/ring_devices`), named like Nest cameras; the Ring
  device id can be used in `DOORBELL_CAMERAS`.
- **Events.** Each poll lists the camera's recordings of the lookback window
  (`clients_api/video_search/history`) and forwards motion and ring events;
  live views (kind `on_demand`) are left out. Ring keeps recordings only with
  a Ring Protect plan. Clips are downloaded whole from the link Ring gives
  (`clients_api/dings/<id>/recording`) and remuxed like Nest clips.
- **Live view.** The agent opens Ring's signalling websocket with a ticket
  (`clap/ticket/request/signalsocket`), sends a `live_view` offer, trickles
  ICE candidates, applies Ring's answer and activates the session. Battery
  models are handled like Nest battery doorbells: their stream stops 3 s after
  the last viewer, and when Ring ends it the viewers are dropped rather than
  the camera woken again.

| Request | Use |
|---|---|
| `POST oauth.ring.com/oauth/token` | password + 2FA code → refresh token; refresh token → access token |
| `POST api.ring.com/clients_api/session` | registers the agent (hardware id), every 12 hours |
| `GET api.ring.com/clients_api/ring_devices` | doorbells and cameras |
| `GET api.ring.com/clients_api/video_search/history` | recordings in a time range |
| `GET api.ring.com/clients_api/dings/<id>/recording` | link to a recording's MP4 |
| `POST prd-api-us.prd.rings.solutions/api/v1/clap/ticket/request/signalsocket` | live view ticket |
| `wss://api.prod.signalling.ring.devices.a2z.com/ws` | live view signalling (`live_view`, `sdp`, `ice`, `activate_session`, `close`) |

Event clips arrive with the poll, up to a minute after the event. Ring's push
notifications (Firebase) would make that instant; they are not implemented.

## Layout

```
cmd/doorbell         run, list, login, sdm-login, ring-login, live-test, version
internal/provider    the camera provider interface (Provider, LiveProvider)
internal/provider/nestcam  Google Nest provider
internal/provider/ring     Ring provider: sign-in, devices, recordings, live view
internal/agent       poll loop, camera mapping, heartbeats, download and upload
internal/google      sign-in (master token, access tokens) and home graph
internal/nest        event manifest and clip download
internal/sdm         official SDM API: OAuth, devices, WebRTC stream commands
internal/live        WebRTC relay to viewers (Pion); SDM stream for Nest
internal/liveview    Hub live view requests → relay per camera; record button
internal/record      live H.264 RTP → fragmented MP4
internal/hubmqtt     the Kerberos Agent's MQTT protocol with Hub
internal/mp4         remux to fragmented MP4, duration
internal/upload      tus and legacy uploads to Vault and Hub
internal/heartbeat   agent heartbeat payload
internal/checkpoint  forwarded events per target
internal/config      environment
```

## Not affiliated with Google or Ring

This is not an official Google integration. Event clips are read through the
undocumented endpoints the Google Home app uses, signed in with a Google
master token; Google can change or block them at any time, and using them may
not be covered by Google's terms. The master token gives access to the whole
Google account: treat it as a password and prefer a separate Google account
invited to the home. Live view uses Google's official Smart Device Management
API. The same goes for Ring: the Ring provider uses the undocumented API of
the Ring app, which Ring can change or block, and which its terms may not
cover; the refresh token gives access to the Ring account.

## Credits

The Google sign-in and event clip download are a Go port of what these MIT
licensed projects worked out:

- [gpsoauth](https://github.com/simon-weber/gpsoauth), Simon Weber: master
  token login and access tokens
- [glocaltokens](https://github.com/leikoilja/glocaltokens), Ilja Leiko: the
  Google Home graph request
- [google-nest-telegram-sync](https://github.com/TamirMa/google-nest-telegram-sync),
  TamirMa: the Nest event manifest and clip endpoints

The Ring provider follows the Ring protocol as documented by the code of:

- [ring-client-api](https://github.com/dgreif/ring), Dusty Greif (MIT): Ring
  sign-in, sessions, devices, recordings
- [go2rtc](https://github.com/AlexxIT/go2rtc), Alexey Khit (MIT): Ring live
  view signalling in Go

## License

MIT, see [LICENSE](LICENSE).
