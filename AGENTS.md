# amcore-go

`github.com/AMDL-Web/amcore-go` is the single source of truth for pure-Go (`CGO_ENABLED=0`) Apple Music core protocol, DRM, MP4, lyrics, wrapper, playback, and activity logic shared across:

- `AMDL-Web/apple-music-downloader` (`amdl` CLI / Web / Desktop; root + `tools/temaridiff`)
- `LYJW131/ringo` (native desktop Apple Music player)
- `LYJW131/mygo-music-apple-music` (MyGo Music plugin `helper/`)
- `AMDL-Web/native-lite` (groundtruth verification tooling)

## Ownership Boundary (Anti-Fork Contract)

- **Must live in `amcore-go` (never duplicated in downstream repos)**:
  - FairPlay CBCS & Widevine L3 CDM decryption (`fairplay`, `widevine`)
  - HLS playlist parsing & variant scoring (`hls`)
  - TTML lyrics parsing & conversion (`lyrics`)
  - AMP API / WebPlayback client & token refresh (`ampapi`)
  - Wrapper client protocol, key cache, and multi-account `NativeHub` host (`wrapper`, `wrapperhost`)
  - fMP4 streaming box parser, `KeySource` caching, plausibility refresh protocol, sample extraction, passthrough/refragment encoding, ALAC terminator verification/repair, and `ludt` loudness (`mp4`)
  - Local loopback proxy (`amhelper`), stream resolver (`playback`), progressive audio engine (`player`), and play-activity reporting (`activity`)
- **Stays in downstream repos**:
  - `apple-music-downloader`: transfer scheduler, segmented HTTP, checkpoint resume, live download/decrypt overlap, progressive flat M4A output + tagging, job queue, API/Web/Desktop UI.
  - `ringo`: native desktop UI, library views, queue & session glue.
  - `mygo-music-apple-music`: MyGo Music TypeScript plugin bridge and host adapters.
- **API evolution rule**: When a downstream consumer needs a new integration point, expose a **cohesive high-level capability or callback contract** (for example `mp4.DecryptFragments`) that shares the internal state machine with existing APIs. Do **not** export scattered low-level helpers so a downstream repo can re-implement the box loop or key-refresh state machine on its own.

## Cross-Repo Development & Release Flow

1. **Local multi-repo development**: Use a temporary untracked Go workspace (`GOWORK=/tmp/amcore.work`) spanning `amcore-go` and the downstream repo to test and benchmark changes end-to-end before opening PRs. Never commit local `replace` directives.
2. **Release with semver tags, not pseudo-versions**:
   - Land changes to `amcore-go` `main` via PR (DCO `git commit -s`), wait for CI across all 5 modules (`.`, `activity`, `playback`, `player`, `wrapperhost`).
   - Tag the root module (`vX.Y.Z`) and push the tag.
   - Run `./scripts/bump-submodules.sh vX.Y.Z` to sync `playback`, `player`, and `wrapperhost` onto the new root tag, merge that PR, and tag any updated submodules (`playback/v...`, `player/v...`, `wrapperhost/v...`).
   - Sync downstream repos via `./scripts/sync-downstreams.sh` (or each downstream repo's `amcore-sync.yml` workflow) so every consumer stays aligned on released semver tags.

## Checking a Change

```bash
CGO_ENABLED=0 go vet ./...
go test -race ./...
for mod in activity playback player wrapperhost; do
  (cd "$mod" && CGO_ENABLED=0 go vet ./... && go test -race ./...)
done
```
