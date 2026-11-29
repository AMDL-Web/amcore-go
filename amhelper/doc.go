// Package amhelper implements the unified local Apple Music playback proxy
// shared by in-process Go callers (such as Ringo) and out-of-process plugins
// via cmd/amhelper (such as mygo-music-apple-music).
//
// It delegates FairPlay decryption, Widevine L3 CDM sessions, HLS playlist
// parsing/selection, fragmented MP4 streaming decryption + plausibility checks
// + ISO 14496-12 loudness (tlou/alou), and AMDL-Web/wrapper RPC + template
// caching to the sibling amcore-go packages.
//
// [Start] listens on 127.0.0.1 under an unguessable 128-bit secret prefix and
// exposes:
//
//	GET  <base>/health              liveness probe ({ok: true})
//	GET  <base>/status              wrapper {ready, regions}
//	POST <base>/wake                wakes a sleeping remote wrapper
//	GET  <base>/accounts            {accounts: [{id, region, name}]}
//	GET  <base>/token?account=      account media-user-token
//	GET  <base>/find/<id>           resolves HLS variant & loudness without keys
//	GET  <base>/prepare/<id>        resolves HLS variant, loudness, and fetches keys
//	GET  <base>/song/<id>.m4a       streams decrypted FairPlay audio (1s fMP4 chunks)
//	POST <base>/aac/<id>            registers Widevine AAC-LC stream & reads loudness
//	GET  <base>/aac/<id>.m4a        streams decrypted CENC AAC-LC audio (1s fMP4 chunks)
//	POST <base>/widevine/challenge  creates a Widevine L3 license challenge
//	POST <base>/widevine/keys       parses a Widevine L3 license response
//	POST <base>/cover/<name>        fetches & downscales a blobstore playlist cover
//	POST <base>/upload/<id>         registers a blobstore uploaded song
//	GET  <base>/upload/<id>.m4a     serves an uploaded song with Range & caching
package amhelper
