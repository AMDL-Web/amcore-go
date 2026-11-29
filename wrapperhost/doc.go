// Package wrapperhost coordinates the wrapper an app plays lossless audio
// through: a remote wrapper-manager, or the local one run by a bundled
// amdl-vz micro-VM. It starts the local wrapper lazily, stops it when idle,
// keeps an embedded amcore-go/amhelper server pointed at the active wrapper,
// and serves the one-time loopback sign-in page for Apple ID two-factor
// verification.
package wrapperhost
