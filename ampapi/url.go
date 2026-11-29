package ampapi

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// URLType identifies the Apple Music resource type parsed from a URL.
type URLType string

const (
	TypeSong     URLType = "song"
	TypeAlbum    URLType = "album"
	TypePlaylist URLType = "playlist"
	TypeArtist   URLType = "artist"
	TypeVideo    URLType = "music-video"
	TypeStation  URLType = "station"
)

// ParsedURL holds the storefront, resource type, and identifier extracted from
// an Apple Music web URL.
type ParsedURL struct {
	Raw        string  `json:"raw"`
	Storefront string  `json:"storefront"`
	Type       URLType `json:"type"`
	ID         string  `json:"id"`
	// TrackID is the ?i= song ID of an album link, regardless of albumTrackURLMode.
	TrackID string `json:"track_id,omitempty"`
}

var storefrontPattern = regexp.MustCompile(`^[a-z]{2}$`)

const (
	appleMusicHost          = "music.apple.com"
	betaAppleMusicHost      = "beta.music.apple.com"
	classicalAppleMusicHost = "classical.music.apple.com"
	linkShape               = "expected https://music.apple.com/{storefront}/{album|song|playlist|artist|station|music-video}/..."
)

// ParseURL parses an Apple Music web link (music.apple.com, beta.music.apple.com,
// or classical.music.apple.com). albumTrackURLMode must be "song" (default when
// empty) or "album", controlling whether /album/...?i=<songID> resolves as
// TypeSong or TypeAlbum.
func ParseURL(raw, albumTrackURLMode string) (ParsedURL, error) {
	if albumTrackURLMode == "" {
		albumTrackURLMode = "song"
	}
	if albumTrackURLMode != "song" && albumTrackURLMode != "album" {
		return ParsedURL{}, fmt.Errorf("invalid album_track_url_mode %q (expected song or album)", albumTrackURLMode)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ParsedURL{}, err
	}
	if u.Host == "" {
		return ParsedURL{}, fmt.Errorf("not an http(s) URL; %s", linkShape)
	}
	host := strings.ToLower(u.Host)
	if host != appleMusicHost && host != betaAppleMusicHost && host != classicalAppleMusicHost {
		return ParsedURL{}, fmt.Errorf("unsupported host %q; %s", u.Host, linkShape)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 {
		return ParsedURL{}, fmt.Errorf("invalid Apple Music URL")
	}
	storefront := strings.ToLower(parts[0])
	if !storefrontPattern.MatchString(storefront) {
		return ParsedURL{}, fmt.Errorf("invalid storefront %q", storefront)
	}
	kind := URLType(parts[1])
	if host == classicalAppleMusicHost && (kind == TypeVideo || kind == TypeStation) {
		return ParsedURL{}, fmt.Errorf("unsupported Apple Music Classical URL type %q", kind)
	}
	id := parts[len(parts)-1]
	switch kind {
	case TypeAlbum:
		songID := u.Query().Get("i")
		if songID != "" && albumTrackURLMode == "song" {
			return ParsedURL{Raw: raw, Storefront: storefront, Type: TypeSong, ID: songID, TrackID: songID}, nil
		}
		return ParsedURL{Raw: raw, Storefront: storefront, Type: TypeAlbum, ID: id, TrackID: songID}, nil
	case TypeSong, TypePlaylist, TypeArtist, TypeStation, TypeVideo:
		return ParsedURL{Raw: raw, Storefront: storefront, Type: kind, ID: id}, nil
	default:
		return ParsedURL{}, fmt.Errorf("unsupported Apple Music URL type %q", kind)
	}
}
