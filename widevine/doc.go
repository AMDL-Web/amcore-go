// Package widevine implements a pure-Go, zero-dependency Widevine L3 CDM
// sufficient to generate signed license requests (RSA-PSS-SHA1) and parse
// verified license responses (RSA-OAEP-SHA1, AES-CMAC key derivation,
// HMAC-SHA256 signature verification, and AES-128-CBC content-key decryption).
//
// Callers may use the embedded L3 test device via [DefaultDevice] /
// [NewSession] / [NewSessionFromPSSH], or load their own Widevine Device (.wvd
// v2) file via [ParseWVD] / [ParseWVDBase64].
package widevine
