# amcore-go

**`amcore-go`** (`github.com/AMDL-Web/amcore-go`) is the unified, pure-Go (`CGO_ENABLED=0`) Apple Music core library shared across downloaders, desktop players, MCP/CLI tools, and wrapper clients.

## Design Principles

1. **Strict `CGO_ENABLED=0` across all platforms** — Zero CGo, zero Rust/FFI toolchains, and zero mandatory external binaries (`ffmpeg` / `MP4Box`) for FairPlay decryption, Widevine L3 CDM, HLS parsing, lyrics conversion, MP4 streaming/re-fragmentation/ALAC repair, and animated cover decoding.
2. **Strict dependency hygiene & module isolation**:
   - The root module (`github.com/AMDL-Web/amcore-go`) keeps dependencies minimal so headless CLI/server consumers remain tiny and auditable:
     - `fairplay`, `widevine`, `hls`, `lyrics`, `wrapper`: **Go standard library only** (zero third-party imports).
     - `ampapi`: stdlib + `golang.org/x/time/rate` + `amcore-go/hls`.
     - `mp4`: stdlib + `github.com/Eyevinn/mp4ff` + `amcore-go/fairplay`.
     - `amhelper`, `cmd/amhelper`: stdlib + internal `amcore-go/{fairplay,widevine,hls,mp4,wrapper}` only (zero additional third-party deps).
   - Heavyweight runtime/platform dependencies (`wazero`, `purego`, embedded decoder WebAssembly) are isolated inside the independent nested Go modules `github.com/AMDL-Web/amcore-go/motionvideo` and `github.com/AMDL-Web/amcore-go/player` so importing `amcore-go` never pulls them in.
3. **Zero UI framework dependencies** — Every package (including `motionvideo`) is completely UI-agnostic. Desktop apps using `mygo/ui`, Wails, Gio, or Ebiten wrap `motionvideo.Decoder` with a few lines of glue.
4. **Hardened defaults** — HTTPS-only + allowed-host credential pinning on both initial requests and redirect hops (`ampapi`), single-flight token/key deduplication, 429 cooldown gates, atomic `0600`/`0700` disk caches, and bounded response/file readers.

---

## Package Inventory

### Root Module (`github.com/AMDL-Web/amcore-go`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`fairplay`** | None (stdlib only) | Pure-Go translation of Temari v0.5.1 FairPlay white-box SAMPLE-AES decryption (`ParseTemplate`, `Template.DecryptSample`, immutable & concurrency-safe). |
| **`widevine`** | None (stdlib only) | Pure-Go Widevine L3 CDM (`DefaultDevice`, `ParseWVD`, `ParseWVDBase64`, `NewSession`, `NewSessionFromPSSH`, RSA-PSS-SHA1 challenge signing, RSA-OAEP-SHA1 + AES-CMAC + HMAC-SHA256 + AES-128-CBC license parsing). |
| **`hls`** | None (stdlib only) | Unified Apple Music HLS master & media playlist parsing: audio stream selection (`ParseAudioMaster`, `PickAudio`, codec/bit-depth/sample-rate scoring), multi-DRM-safe FairPlay & Widevine AAC-LC media playlists (`ParseMediaPlaylist`, `ParseAACLCMedia`, RFC 8216 §4.3.2.2 implicit `#EXT-X-BYTERANGE` offsets), and animated-cover video playlists (`ParseVideoMaster`, `PickVideoByBounds`, `PickVideoByShortSide`, `ParseVideoMedia`). |
| **`lyrics`** | None (stdlib only) | TTML parser and formatter for synced line, syllable (word-by-word), background vocal, translation, and romanization tracks (`ParseTTML`, `FormatLRC`, `FormatEnhancedLRC`, `FormatSRT`, `FormatTTML`). |
| **`wrapper`** | None (stdlib only) | Client for `AMDL-Web/wrapper` (bare `wrapper-lite` and multi-account `wrapper-manager` v2): 7-connection / 5s-idle pool with priority permit lanes (`playback`/`manifest`/`data`), Bearer vs JSON envelope 401 distinction, in-memory LRU + optional disk `TemplateStore` (`DirStore`) with pinned prefetch key, parallel in-process FairPlay decryption, multi-account token lookup, and 2FA login flow. |
| **`ampapi`** | `golang.org/x/time` | Hardened Apple Music AMP API & WebPlayback client: automatic web-player JWT scraping + single-flight refresh + `RunTokenRefresher`, shared `RequestGate` (semaphore + rate limiter + 429 Retry-After cooldown + 1x POST retry), initial-hop & redirect credential pinning (`AllowedAPIHosts`, HTTPS-only), catalog/search/album/playlist/artist/motion-artwork/lyrics APIs, multi-account `AccountStorefront` cache, `EnhancedHLSSatisfiesMaxRate` optimization, and `PlaybackError` code classification. |
| **`mp4`** | `github.com/Eyevinn/mp4ff` | Pure-Go ISO BMFF / fragmented MP4 pipeline: init segment preparation & encryption stripping (`PrepareInit`, `InspectInitEncryption`, `SkipPriming`), unified FairPlay CBCS & Widevine CENC streaming decryption with optional low-latency re-fragmentation (`DecryptStream`), ALAC/AAC decryption plausibility checks (`PlausibleALAC`, `PlausibleAAC`), ISO/IEC 14496-12 `ludt` loudness / Sound Check (`ReadLoudness`), and pure-Go ALAC packet terminator repair & layout verification (`RepairALACTerminators`, `VerifyMP4Layout`). |
| **`amhelper`** | None beyond sibling `amcore-go` pkgs | Unified local loopback playback proxy (`Config`, `Server`, `Start`, `BaseURL`, `Secret`, `SetWrapper`, `Close`) bound to `127.0.0.1` under an unguessable 128-bit secret prefix. Consolidates the previously forked `ringo` and `mygo-music-apple-music` helpers (~63.7% LOC reduction), delegating FairPlay/Widevine/HLS/fMP4/wrapper operations to sibling packages with server-context-bound background goroutines. Routes: `/health`, `/status`, `/wake`, `/accounts`, `/token`, `/find/{id}`, `/prepare/{id}`, `/song/{id}.m4a`, `/aac/{id}`, `/aac/{id}.m4a`, `/widevine/challenge`, `/widevine/keys`, `/cover/{name}`, `/upload/{id}`, `/upload/{id}.m4a`. |
| **`cmd/amhelper`** | None beyond `amhelper` | Drop-in `CGO_ENABLED=0` CLI binary wrapping `amhelper`: reads JSON config from stdin, prints `{"port","secret"}` to stdout, and shuts down cleanly on stdin EOF or `SIGINT`/`SIGTERM`. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/motionvideo`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`motionvideo`** | `mp4ff`, `purego`, `wazero`, `amcore-go/hls` | UI-agnostic, `CGO_ENABLED=0` Apple Music animated-cover video decoder, HLS fetcher, and disk LRU cache. Exports `Frame{Image *image.RGBA, Duration time.Duration}` and `Decoder{Next, Rewind, Close}`. Uses macOS AVFoundation hardware decoding + Accelerate SIMD `vImagePermuteChannels_ARGB8888` via `purego` (`Play` / `PlayFile`), falling back to embedded `wasm/h264.wasm` (libavcodec compiled to WebAssembly) via `wazero` on `amd64`/`arm64` with optional disk compilation caching (`SetCacheDir`). Reuses `amcore-go/hls` for variant selection (`FetchByBounds`, `FetchByShortSide`, `DownloadByBounds`, `DownloadByShortSide`) and ships an atomic LRU `Cache`. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/playback`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`playback`** | `amcore-go` root only | The shared “song + quality → playable stream” resolver consumed by Ringo and the MyGo Music plugin helper. Apps inject their own token providers, storefront, HTTP/API policy, wrapper endpoint and amhelper base, keeping account renewal and security policy outside the core. It persists bounded `0600` AAC song/key state, Widevine content keys by KID, audio traits and negative FairPlay answers in its cache directory. It is deliberately independent of `player`: resolution returns plain stream data and the app/player glue opens it. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/activity`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`activity`** | None (stdlib only) | Shared MusicKit play-activity reporter. Apps feed real player positions and the container a song plays from; the reporter owns start/end event ordering, MusicKit end reasons, scrub pairs, duration memory, flush semantics, token providers, on/off policy and one-event-per-request POSTs to Apple's activity service. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/wrapperhost`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`wrapperhost`** | `amcore-go` root only | Shared local/remote wrapper host. Chooses the configured backend, boots local `amdl-vz` only when needed and stops it when idle, keeps embedded `amhelper` synchronized, serves the secret-prefixed loopback sign-in page, exposes native-window and direct Apple Account login APIs, selects wrapper accounts exactly by instance ID or Apple ID (never region), and owns token refresh timing through `AccountToken`. |

### Independent Nested Module (`github.com/AMDL-Web/amcore-go/player`)

| Package | Third-Party Deps | Purpose & Key Capabilities |
| :--- | :--- | :--- |
| **`player`** | `purego`, `wazero`, `mygo` audio decoders, `amcore-go/mp4` | UI-agnostic, `CGO_ENABLED=0` progressive playback engine for ALAC, AAC-LC and HE-AAC in MP4. `Engine` is the shared orchestration core: it downloads progressively to memory or an opt-in bounded disk cache, decodes as bytes arrive, opens and prefetches one track ahead, activates/pauses/resumes/seeks playback with optional fades, applies Sound Check / loudness gain and a perceptual volume curve, can follow the output device's sample rate, optionally measures a recent 24-band spectrum, and reports started, buffering, natural-end, error and format events through callbacks rather than a UI framework. |
| **`player/audio`** | `purego` | Mixer and system audio output for macOS, Linux and Windows, originally MyGo's MIT-licensed `audio` package, with device sample-rate matching/restoration, seamless sample-rate switching, pause-at-0ms where supported, seeking and time stretching. Its MIT license remains in `player/audio/LICENSE`. |
| **`player/heaac`** | `wazero`, `mygo` AAC decoder packages | HE-AAC decoding through FFmpeg's AAC decoder compiled to `wasm/aac.wasm` and run with `wazero`. AAC-LC continues to use MyGo's Go decoder. The embedded FFmpeg parts are LGPL-2.1-or-later; `player/heaac/wasm/build.sh` rebuilds the exact decoder from pinned FFmpeg sources, and `player/heaac/wasm/LGPL-2.1.txt` carries the license text. |

---

## How Consumers Use `amcore-go`

- **`apple-music-downloader` (AMDL CLI / Web / Desktop)**:
  - **CLI & Backend** imports root packages (`ampapi`, `hls`, `lyrics`, `fairplay`, `widevine`, `wrapper`, `mp4`) — replacing bespoke playlist parsers, TTML converters, Widevine/FairPlay plumbing, `MP4Box`/`ffmpeg` ALAC repair subprocesses, and wrapper connection management with one zero-CGo Go core.
  - **Desktop (`amdl-desktop`)** additionally imports `github.com/AMDL-Web/amcore-go/motionvideo` to decode animated covers in-process via AVFoundation (macOS) or `wazero` WASM (Windows/Linux), eliminating per-cover `ffmpeg` subprocesses while reading directly from its disk cache via `PlayFile`.
- **`ringo` (native desktop Apple Music player)**:
  - Imports `amhelper` directly in-process (`amhelper.Start` + `SetWrapper`) alongside `ampapi` and `lyrics` for FairPlay/Widevine streaming decryption, 1s fMP4 re-fragmentation, track+album Sound Check loudness (`tlou`+`alou`), resumable CDN Range streaming, and blobstore covers/uploads; imports `motionvideo` wrapped in a 5-line `mygo/ui.VideoDecoder` adapter; imports `player` for progressive cached playback, queue-ahead opening, fades, spectrum measurement, starvation detection and system audio output.
- **`mygo-music-apple-music` (Electron / Node native plugin)**:
  - Spawns the `cmd/amhelper` binary directly (exact stdin JSON → stdout `{"port","secret"}` handshake and full route compatibility, while `playback` performs Widevine licensing in Go), or embeds `playback` plus `player` for the helper's resolution and playback engine with `CGO_ENABLED=0` across macOS, Linux, and Windows.
- **`wrapper` / `wrapper-manager` tooling & MCP servers**:
  - Imports `wrapper`, `ampapi`, `hls`, and `lyrics` with minimal transitive dependencies (zero `mp4ff`, zero `wazero`, zero `purego`).

---

## Building & Testing

Root module:

```bash
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...
```

Nested `motionvideo`, `playback`, `activity`, `wrapperhost` and `player` modules:

```bash
cd motionvideo
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...

cd ../player
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...
```

Run the same `go vet`/`go test` pair in `playback`, `activity` and `wrapperhost`. The nested modules are normally tested through a consumer `go.work` until their first public tags exist.

Cross-compilation verification (zero CGo required):

```bash
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go vet ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./...
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go vet ./...
```

---

## License

Licensed under the **GNU Affero General Public License v3.0 (AGPL-3.0)** — see [LICENSE](LICENSE).

Portions of `fairplay/` are translated from [Temari](https://github.com/WorldObservationLog/Temari) (MIT License; copyright notice preserved in `fairplay/doc.go`).

`player/audio/` began as [MyGo](https://github.com/egoist/mygo)'s MIT-licensed `audio` package; its license remains in `player/audio/LICENSE`. `player/heaac/wasm/aac.wasm` contains FFmpeg's AAC decoder and libavutil alone; those FFmpeg parts are LGPL-2.1-or-later. Their pinned source and exact rebuild steps are in `player/heaac/wasm/build.sh`, and the license text is in `player/heaac/wasm/LGPL-2.1.txt`. Neither FFmpeg build includes FFmpeg's GPL or nonfree parts.

