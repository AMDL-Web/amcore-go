// Package player is amcore-go's shared UI-agnostic playback core.
//
// It progressively downloads and decodes ALAC, AAC-LC and HE-AAC streams,
// keeps them in a bounded disk cache when asked, opens one track ahead, and
// drives the system output through package audio. Applications own their
// queues, threading and user interfaces; the engine reports ends and state by
// callbacks and values only.
package player
