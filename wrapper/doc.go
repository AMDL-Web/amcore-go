// Package wrapper implements the HTTP client for AMDL-Web/wrapper (both bare
// wrapper-lite and multi-account wrapper-manager v2).
//
// It manages wrapper-lite's strict concurrency constraints (7-connection cap
// with 5-second idle timeout to stay inside wrapper-lite's 8-thread server,
// priority-ordered playback/manifest/data permit lanes), optional Bearer token
// authentication, FairPlay white-box key template caching (in-memory LRU with
// pinned prefetch key plus optional persistent [TemplateStore]), parallel
// in-process sample decryption via [github.com/AMDL-Web/amcore-go/fairplay],
// multi-account media-user-token retrieval, and wrapper-manager 2FA login.
package wrapper
