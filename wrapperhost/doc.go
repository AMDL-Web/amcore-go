// Package wrapperhost supervises native-lite-server processes via CLI protocol
// v2 and coordinates the wrapper backend an app uses for Apple Music playback
// and downloads: a remote wrapper-manager, a multi-account in-process
// NativeHub, or Host's lazy-started local native-lite (with macOS amdl-vz
// fallback). It also keeps an embedded amcore-go/amhelper server pointed at
// the active wrapper and serves the one-time loopback sign-in page for Apple
// ID two-factor verification.
package wrapperhost
