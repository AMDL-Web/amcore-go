package ampapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/AMDL-Web/amcore-go/hls"
)

const (
	maxSongBatchSize        = 300
	defaultStationNextLimit = 10
	webALACMaxSampleRate    = 48000
	topHiResSampleRate      = 192000
	topHiResBitDepth        = 24
)

// ArtworkColors holds the optional hex color palette (without "#") attached to artwork.
type ArtworkColors struct {
	BgColor    string
	TextColor1 string
	TextColor2 string
	TextColor3 string
	TextColor4 string
}

// Song holds normalized catalog song metadata.
type Song struct {
	ID                    string
	Name                  string
	ArtistName            string
	AlbumName             string
	ComposerName          string
	GenreNames            []string
	ReleaseDate           string
	TrackNumber           int
	DiscNumber            int
	TrackCount            int
	DiscCount             int
	DurationInMillis      int
	ISRC                  string
	ContentRating         string
	HasLyrics             bool
	AppleDigitalMaster    bool
	ArtworkURL            string
	AlbumArtworkURL       string
	ArtistArtworkURL      string
	ArtworkColors         ArtworkColors
	AlbumArtworkColors    ArtworkColors
	EnhancedHLS           string
	AlbumID               string
	AlbumArtist           string
	AlbumArtistID         string
	AlbumArtistArtworkURL string
	AlbumRelease          string
	Copyright             string
	RecordLabel           string
	UPC                   string
	ArtistID              string
	ArtistURL             string
	HiResLossless         bool
	AudioTraits           []string
	URL                   string
}

// Collection represents a catalog album, playlist, or station track listing.
type Collection struct {
	ID                 string
	Type               URLType
	Name               string
	Artist             string
	ArtworkURL         string
	ArtworkColors      ArtworkColors
	ArtistID           string
	ArtistArtworkURL   string
	ArtistURL          string
	ReleaseDate        string
	GenreNames         []string
	ContentRating      string
	AppleDigitalMaster bool
	URL                string
	TrackCount         int
	AudioTraits        []string
	IsSingle           bool
	Tracks             []Song
}

// Artist holds catalog artist metadata.
type Artist struct {
	ID            string
	Name          string
	URL           string
	GenreNames    []string
	ArtworkURL    string
	ArtworkColors ArtworkColors
}

// StationInfo holds catalog metadata for an Apple Music radio station.
type StationInfo struct {
	ID            string
	Name          string
	ArtworkURL    string
	ArtworkColors ArtworkColors
	Format        string
	IsLive        bool
}

// Downloadable reports whether the station resolves to a finite track list.
func (s StationInfo) Downloadable() bool { return s.Format == "tracks" }

// MotionArtwork holds an album's animated cover HLS master playlist URLs and palettes.
type MotionArtwork struct {
	Square       string
	Tall         string
	SquareColors ArtworkColors
	TallColors   ArtworkColors
}

// --- Raw JSON decoding structs ---

type rawArtwork struct {
	URL        string `json:"url"`
	BgColor    string `json:"bgColor"`
	TextColor1 string `json:"textColor1"`
	TextColor2 string `json:"textColor2"`
	TextColor3 string `json:"textColor3"`
	TextColor4 string `json:"textColor4"`
}

func (a rawArtwork) colors() ArtworkColors {
	return ArtworkColors{
		BgColor:    a.BgColor,
		TextColor1: a.TextColor1,
		TextColor2: a.TextColor2,
		TextColor3: a.TextColor3,
		TextColor4: a.TextColor4,
	}
}

type rawArtist struct {
	ID         string `json:"id"`
	Attributes struct {
		Name       string     `json:"name"`
		URL        string     `json:"url"`
		GenreNames []string   `json:"genreNames"`
		Artwork    rawArtwork `json:"artwork"`
	} `json:"attributes"`
}

type rawAlbum struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Name                string     `json:"name"`
		ArtistName          string     `json:"artistName"`
		ArtistURL           string     `json:"artistUrl"`
		GenreNames          []string   `json:"genreNames"`
		ReleaseDate         string     `json:"releaseDate"`
		TrackCount          int        `json:"trackCount"`
		Copyright           string     `json:"copyright"`
		RecordLabel         string     `json:"recordLabel"`
		UPC                 string     `json:"upc"`
		Artwork             rawArtwork `json:"artwork"`
		ContentRating       string     `json:"contentRating"`
		IsMasteredForItunes bool       `json:"isMasteredForItunes"`
		IsSingle            bool       `json:"isSingle"`
		URL                 string     `json:"url"`
		AudioTraits         []string   `json:"audioTraits"`
	} `json:"attributes"`
	Relationships struct {
		Tracks  rawSongPage `json:"tracks"`
		Artists struct {
			Data []rawArtist `json:"data"`
		} `json:"artists"`
	} `json:"relationships"`
}

type rawSong struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Name                 string     `json:"name"`
		ArtistName           string     `json:"artistName"`
		AlbumName            string     `json:"albumName"`
		ComposerName         string     `json:"composerName"`
		GenreNames           []string   `json:"genreNames"`
		ReleaseDate          string     `json:"releaseDate"`
		TrackNumber          int        `json:"trackNumber"`
		DiscNumber           int        `json:"discNumber"`
		DurationInMillis     int        `json:"durationInMillis"`
		ISRC                 string     `json:"isrc"`
		ContentRating        string     `json:"contentRating"`
		IsAppleDigitalMaster bool       `json:"isAppleDigitalMaster"`
		HasLyrics            bool       `json:"hasLyrics"`
		HasTimeSyncedLyrics  bool       `json:"hasTimeSyncedLyrics"`
		Artwork              rawArtwork `json:"artwork"`
		ExtendedAssetUrls    struct {
			EnhancedHLS string `json:"enhancedHls"`
		} `json:"extendedAssetUrls"`
		AudioTraits []string `json:"audioTraits"`
		URL         string   `json:"url"`
	} `json:"attributes"`
	Relationships struct {
		Albums struct {
			Data []rawAlbum `json:"data"`
		} `json:"albums"`
		Artists struct {
			Data []rawArtist `json:"data"`
		} `json:"artists"`
	} `json:"relationships"`
}

type rawSongPage struct {
	Data []rawSong `json:"data"`
	Next string    `json:"next"`
}

type rawPlaylist struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Name        string     `json:"name"`
		CuratorName string     `json:"curatorName"`
		ArtistName  string     `json:"artistName"`
		Artwork     rawArtwork `json:"artwork"`
		URL         string     `json:"url"`
		AudioTraits []string   `json:"audioTraits"`
	} `json:"attributes"`
	Relationships struct {
		Tracks  rawSongPage `json:"tracks"`
		Library struct {
			Data []struct {
				Attributes struct {
					Artwork rawArtwork `json:"artwork"`
				} `json:"attributes"`
			} `json:"data"`
		} `json:"library"`
	} `json:"relationships"`
}

type rawMotionClip struct {
	Video        string     `json:"video"`
	PreviewFrame rawArtwork `json:"previewFrame"`
}

func mapSong(raw rawSong) Song {
	a := raw.Attributes
	hiRes := false
	for _, trait := range a.AudioTraits {
		if trait == "hi-res-lossless" {
			hiRes = true
			break
		}
	}
	s := Song{
		ID:                 raw.ID,
		Name:               a.Name,
		ArtistName:         a.ArtistName,
		AlbumName:          a.AlbumName,
		ComposerName:       a.ComposerName,
		GenreNames:         a.GenreNames,
		ReleaseDate:        a.ReleaseDate,
		TrackNumber:        a.TrackNumber,
		DiscNumber:         a.DiscNumber,
		DurationInMillis:   a.DurationInMillis,
		ISRC:               a.ISRC,
		ContentRating:      a.ContentRating,
		HasLyrics:          a.HasLyrics || a.HasTimeSyncedLyrics,
		AppleDigitalMaster: a.IsAppleDigitalMaster,
		ArtworkURL:         a.Artwork.URL,
		ArtworkColors:      a.Artwork.colors(),
		EnhancedHLS:        a.ExtendedAssetUrls.EnhancedHLS,
		HiResLossless:      hiRes,
		AudioTraits:        a.AudioTraits,
		URL:                a.URL,
	}
	if len(raw.Relationships.Albums.Data) > 0 {
		al := raw.Relationships.Albums.Data[0]
		s.AlbumID = al.ID
		s.AlbumArtist = al.Attributes.ArtistName
		s.AlbumRelease = al.Attributes.ReleaseDate
		s.AlbumArtworkURL = al.Attributes.Artwork.URL
		s.AlbumArtworkColors = al.Attributes.Artwork.colors()
		s.Copyright = al.Attributes.Copyright
		s.RecordLabel = al.Attributes.RecordLabel
		s.UPC = al.Attributes.UPC
		s.TrackCount = al.Attributes.TrackCount
	}
	if len(raw.Relationships.Artists.Data) > 0 {
		ar := raw.Relationships.Artists.Data[0]
		s.ArtistID = ar.ID
		s.ArtistArtworkURL = ar.Attributes.Artwork.URL
		s.ArtistURL = ar.Attributes.URL
	}
	return s
}

func discTrackTotals(tracks []Song) map[int]int {
	totals := make(map[int]int)
	counts := make(map[int]int)
	for _, t := range tracks {
		disc := max(1, t.DiscNumber)
		counts[disc]++
		if t.TrackNumber > totals[disc] {
			totals[disc] = t.TrackNumber
		}
	}
	for disc, count := range counts {
		if count > totals[disc] {
			totals[disc] = count
		}
	}
	return totals
}

// EnrichWithAlbum fills album-level artwork, artist, and disc/track totals onto song.
func EnrichWithAlbum(song Song, album Collection) Song {
	out := song
	out.AlbumArtworkURL = album.ArtworkURL
	out.AlbumArtworkColors = album.ArtworkColors
	out.AlbumArtistID = album.ArtistID
	out.AlbumArtistArtworkURL = album.ArtistArtworkURL
	out.AlbumArtist = album.Artist
	if out.ArtistURL == "" {
		out.ArtistURL = album.ArtistURL
	}
	maxDisc := 1
	for _, t := range album.Tracks {
		if t.DiscNumber > maxDisc {
			maxDisc = t.DiscNumber
		}
		if t.ID == song.ID {
			out.TrackCount = t.TrackCount
			out.DiscCount = t.DiscCount
		}
	}
	if out.DiscCount == 0 {
		out.DiscCount = maxDisc
	}
	if out.TrackCount == 0 {
		totals := discTrackTotals(album.Tracks)
		if maxDisc <= 1 {
			out.TrackCount = max(totals[1], len(album.Tracks))
		} else if total := totals[max(1, out.DiscNumber)]; total > 0 {
			out.TrackCount = total
		} else {
			out.TrackCount = len(album.Tracks)
		}
	}
	return out
}

// SongMetadata reads one catalog song (with albums/artists relationships and
// extendedAssetUrls.enhancedHls) without fetching the full album.
func (c *Client) SongMetadata(ctx context.Context, storefront, id string) (Song, error) {
	var resp struct {
		Data []rawSong `json:"data"`
	}
	params := url.Values{
		"include": {"albums,artists"},
		"extend":  {"extendedAssetUrls"},
		"l":       {c.language},
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs/%s", c.apiBase, storefront, id)
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Song{}, err
	}
	if len(resp.Data) == 0 {
		return Song{}, RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/songs/%s", storefront, id)}
	}
	return mapSong(resp.Data[0]), nil
}

// Song reads a catalog song and enriches it with album-level track/disc counts
// when an album relationship is present.
func (c *Client) Song(ctx context.Context, storefront, id string) (Song, error) {
	song, err := c.SongMetadata(ctx, storefront, id)
	if err != nil {
		return Song{}, err
	}
	if song.AlbumID != "" {
		if album, err := c.Album(ctx, storefront, song.AlbumID); err == nil && len(album.Tracks) > 0 {
			song = EnrichWithAlbum(song, album)
		}
	}
	return song, nil
}

// SongsBatch fetches up to hundreds of catalog songs in chunked requests of up
// to 300 IDs each (including albums, artists, and extendedAssetUrls). Results
// are returned in the order of unique requested IDs (missing IDs omitted).
func (c *Client) SongsBatch(ctx context.Context, storefront string, ids []string) ([]Song, error) {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil, nil
	}

	byID := make(map[string]Song, len(unique))
	for start := 0; start < len(unique); start += maxSongBatchSize {
		end := min(start+maxSongBatchSize, len(unique))
		chunk := unique[start:end]
		var resp struct {
			Data []rawSong `json:"data"`
		}
		params := url.Values{
			"ids":     {strings.Join(chunk, ",")},
			"include": {"albums,artists"},
			"extend":  {"extendedAssetUrls"},
			"l":       {c.language},
		}
		endpoint := fmt.Sprintf("%s/v1/catalog/%s/songs", c.apiBase, storefront)
		if err := c.get(ctx, endpoint, params, &resp); err != nil {
			return nil, err
		}
		for _, raw := range resp.Data {
			byID[raw.ID] = mapSong(raw)
		}
	}

	out := make([]Song, 0, len(byID))
	for _, id := range unique {
		if s, ok := byID[id]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// Album fetches a catalog album and all pages of its tracks.
func (c *Client) Album(ctx context.Context, storefront, id string) (Collection, error) {
	var resp struct {
		Data []rawAlbum `json:"data"`
	}
	params := url.Values{
		"include":        {"tracks,artists,record-labels"},
		"include[songs]": {"artists"},
		"extend":         {"artistUrl"},
		"l":              {c.language},
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/albums/%s", c.apiBase, storefront, id)
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Collection{}, err
	}
	if len(resp.Data) == 0 {
		return Collection{}, RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/albums/%s", storefront, id)}
	}
	album := resp.Data[0]
	rawTracks, err := c.allTrackPages(ctx, album.Relationships.Tracks)
	if err != nil {
		return Collection{}, err
	}
	var artistID, artistArt, artistURL string
	if len(album.Relationships.Artists.Data) > 0 {
		ar := album.Relationships.Artists.Data[0]
		artistID = ar.ID
		artistArt = ar.Attributes.Artwork.URL
		artistURL = ar.Attributes.URL
	}
	artistURL = firstNonEmpty(artistURL, album.Attributes.ArtistURL)

	tracks := make([]Song, 0, len(rawTracks))
	discCount := 0
	for _, raw := range rawTracks {
		if raw.Type != "songs" {
			continue
		}
		s := mapSong(raw)
		s.AlbumID = album.ID
		s.AlbumName = firstNonEmpty(s.AlbumName, album.Attributes.Name)
		s.AlbumArtist = album.Attributes.ArtistName
		s.AlbumArtistID = artistID
		s.AlbumArtistArtworkURL = artistArt
		s.AlbumRelease = album.Attributes.ReleaseDate
		s.Copyright = album.Attributes.Copyright
		s.RecordLabel = album.Attributes.RecordLabel
		s.UPC = album.Attributes.UPC
		s.TrackCount = album.Attributes.TrackCount
		if s.DiscNumber > discCount {
			discCount = s.DiscNumber
		}
		tracks = append(tracks, s)
	}
	for i := range tracks {
		if discCount > 0 {
			tracks[i].DiscCount = discCount
		}
	}
	if discCount > 1 {
		perDisc := discTrackTotals(tracks)
		for i := range tracks {
			if total := perDisc[max(1, tracks[i].DiscNumber)]; total > 0 {
				tracks[i].TrackCount = total
			}
		}
	}
	return Collection{
		ID:                 album.ID,
		Type:               TypeAlbum,
		Name:               album.Attributes.Name,
		Artist:             album.Attributes.ArtistName,
		ArtworkURL:         album.Attributes.Artwork.URL,
		ArtworkColors:      album.Attributes.Artwork.colors(),
		ArtistID:           artistID,
		ArtistArtworkURL:   artistArt,
		ArtistURL:          artistURL,
		ReleaseDate:        album.Attributes.ReleaseDate,
		GenreNames:         album.Attributes.GenreNames,
		ContentRating:      album.Attributes.ContentRating,
		AppleDigitalMaster: album.Attributes.IsMasteredForItunes,
		URL:                album.Attributes.URL,
		TrackCount:         album.Attributes.TrackCount,
		AudioTraits:        album.Attributes.AudioTraits,
		IsSingle:           album.Attributes.IsSingle,
		Tracks:             tracks,
	}, nil
}

// Playlist fetches a catalog playlist and all pages of its tracks. When
// mediaUserToken is provided for a user playlist (pl.u-*), performs best-effort
// custom cover lookup via include=library.
func (c *Client) Playlist(ctx context.Context, storefront, id, mediaUserToken string) (Collection, error) {
	var resp struct {
		Data []rawPlaylist `json:"data"`
	}
	params := url.Values{"l": {c.language}}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/playlists/%s", c.apiBase, storefront, id)
	if err := c.get(ctx, endpoint, params, &resp); err != nil {
		return Collection{}, err
	}
	if len(resp.Data) == 0 {
		return Collection{}, RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/playlists/%s", storefront, id)}
	}
	pl := resp.Data[0]
	rawTracks, err := c.allTrackPages(ctx, pl.Relationships.Tracks)
	if err != nil {
		return Collection{}, err
	}
	tracks := make([]Song, 0, len(rawTracks))
	for _, raw := range rawTracks {
		if raw.Type != "songs" {
			continue
		}
		tracks = append(tracks, mapSong(raw))
	}
	artworkURL := pl.Attributes.Artwork.URL
	if mediaUserToken != "" && strings.HasPrefix(id, "pl.u-") {
		artworkURL = firstNonEmpty(c.libraryPlaylistArtworkURL(ctx, storefront, id, mediaUserToken), artworkURL)
	}
	return Collection{
		ID:            pl.ID,
		Type:          TypePlaylist,
		Name:          pl.Attributes.Name,
		Artist:        firstNonEmpty(pl.Attributes.CuratorName, pl.Attributes.ArtistName),
		ArtworkURL:    artworkURL,
		ArtworkColors: pl.Attributes.Artwork.colors(),
		URL:           pl.Attributes.URL,
		AudioTraits:   pl.Attributes.AudioTraits,
		Tracks:        tracks,
	}, nil
}

func (c *Client) libraryPlaylistArtworkURL(ctx context.Context, storefront, id, mediaUserToken string) string {
	var resp struct {
		Data []rawPlaylist `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/playlists/%s", c.apiBase, storefront, id)
	if err := c.getWithUserToken(ctx, endpoint, url.Values{"include": {"library"}, "l": {c.language}}, mediaUserToken, &resp); err != nil {
		return ""
	}
	if len(resp.Data) == 0 {
		return ""
	}
	for _, lib := range resp.Data[0].Relationships.Library.Data {
		if lib.Attributes.Artwork.URL != "" {
			return lib.Attributes.Artwork.URL
		}
	}
	return ""
}

// Station fetches catalog metadata for a radio station.
func (c *Client) Station(ctx context.Context, storefront, id string) (StationInfo, error) {
	var resp struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name       string     `json:"name"`
				Artwork    rawArtwork `json:"artwork"`
				IsLive     bool       `json:"isLive"`
				PlayParams struct {
					Format string `json:"format"`
				} `json:"playParams"`
			} `json:"attributes"`
		} `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/stations/%s", c.apiBase, storefront, id)
	if err := c.get(ctx, endpoint, url.Values{"l": {c.language}}, &resp); err != nil {
		return StationInfo{}, err
	}
	if len(resp.Data) == 0 {
		return StationInfo{}, RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/stations/%s", storefront, id)}
	}
	st := resp.Data[0]
	return StationInfo{
		ID:            st.ID,
		Name:          st.Attributes.Name,
		ArtworkURL:    st.Attributes.Artwork.URL,
		ArtworkColors: st.Attributes.Artwork.colors(),
		Format:        st.Attributes.PlayParams.Format,
		IsLive:        st.Attributes.IsLive,
	}, nil
}

// StationNextTracks fetches the next catalog songs for a personalized or curated
// station via POST /v1/me/stations/next-tracks/{id}.
func (c *Client) StationNextTracks(ctx context.Context, id, mediaUserToken string, limit int) ([]Song, error) {
	if strings.TrimSpace(mediaUserToken) == "" {
		return nil, NonRetryableError("station next-tracks requires a media-user-token")
	}
	if limit <= 0 {
		limit = defaultStationNextLimit
	}
	params := url.Values{
		"include[songs]": {"artists,albums"},
		"limit":          {strconv.Itoa(limit)},
		"l":              {c.language},
	}
	endpoint := fmt.Sprintf("%s/v1/me/stations/next-tracks/%s?%s", c.apiBase, id, params.Encode())
	resp, err := c.doWithWebAuth(ctx, appleRequest{
		method:         http.MethodPost,
		url:            endpoint,
		mediaUserToken: mediaUserToken,
	})
	if err != nil {
		return nil, fmt.Errorf("station next-tracks: %w", err)
	}
	var out struct {
		Data []rawSong `json:"data"`
	}
	if err := decodeAPIResponse(resp, &out); err != nil {
		return nil, fmt.Errorf("station next-tracks: %w", err)
	}
	tracks := make([]Song, 0, len(out.Data))
	for _, raw := range out.Data {
		if raw.Type != "songs" {
			continue
		}
		tracks = append(tracks, mapSong(raw))
	}
	return tracks, nil
}

// MotionArtwork fetches an album's animated cover HLS master playlists and
// preview-frame color palettes via extend=editorialVideo.
func (c *Client) MotionArtwork(ctx context.Context, storefront, id string) (MotionArtwork, error) {
	var out struct {
		Data []struct {
			Attributes struct {
				EditorialVideo struct {
					MotionDetailSquare   rawMotionClip `json:"motionDetailSquare"`
					MotionSquareVideo1x1 rawMotionClip `json:"motionSquareVideo1x1"`
					MotionDetailTall     rawMotionClip `json:"motionDetailTall"`
					MotionTallVideo3x4   rawMotionClip `json:"motionTallVideo3x4"`
				} `json:"editorialVideo"`
			} `json:"attributes"`
		} `json:"data"`
	}
	endpoint := fmt.Sprintf("%s/v1/catalog/%s/albums/%s", c.apiBase, storefront, id)
	params := url.Values{
		"extend": {"editorialVideo"},
		"l":      {c.language},
	}
	if err := c.get(ctx, endpoint, params, &out); err != nil {
		return MotionArtwork{}, fmt.Errorf("fetch motion artwork: %w", err)
	}
	if len(out.Data) == 0 {
		return MotionArtwork{}, RequestError{StatusCode: http.StatusNotFound, Path: fmt.Sprintf("/v1/catalog/%s/albums/%s", storefront, id)}
	}
	ev := out.Data[0].Attributes.EditorialVideo
	sq := pickMotionClip(ev.MotionDetailSquare, ev.MotionSquareVideo1x1)
	tall := pickMotionClip(ev.MotionDetailTall, ev.MotionTallVideo3x4)
	return MotionArtwork{
		Square:       sq.Video,
		Tall:         tall.Video,
		SquareColors: sq.PreviewFrame.colors(),
		TallColors:   tall.PreviewFrame.colors(),
	}, nil
}

func pickMotionClip(clips ...rawMotionClip) rawMotionClip {
	for _, clip := range clips {
		if clip.Video != "" {
			return clip
		}
	}
	return rawMotionClip{}
}

func (c *Client) allTrackPages(ctx context.Context, first rawSongPage) ([]rawSong, error) {
	tracks := append([]rawSong(nil), first.Data...)
	seen := make(map[string]struct{})
	for next := strings.TrimSpace(first.Next); next != ""; {
		if _, dup := seen[next]; dup {
			break
		}
		seen[next] = struct{}{}
		nextURL, err := c.resolveNextURL(next)
		if err != nil {
			return nil, err
		}
		var page rawSongPage
		if err := c.get(ctx, nextURL, nil, &page); err != nil {
			return nil, err
		}
		tracks = append(tracks, page.Data...)
		next = strings.TrimSpace(page.Next)
	}
	return tracks, nil
}

func (c *Client) resolveNextURL(next string) (string, error) {
	var raw string
	switch {
	case strings.HasPrefix(next, "http://") || strings.HasPrefix(next, "https://"):
		raw = next
	case strings.HasPrefix(next, "//"):
		return "", fmt.Errorf("%w: scheme-relative pagination URL %q", ErrDisallowedURL, next)
	case strings.HasPrefix(next, "/"):
		raw = c.apiBase + next
	default:
		raw = c.apiBase + "/" + next
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if err := validateAuthURL(u, c.allowedHosts, c.allowInsecureHTTP); err != nil {
		return "", err
	}
	return u.String(), nil
}

// FormatArtworkURL expands Apple Music artwork URL templates ({w}x{h}, {w}, {h},
// {f}, {c}) and rewrites bb.jpg when a different image format is requested.
func FormatArtworkURL(artworkURL, format, size string) string {
	if artworkURL == "" {
		return ""
	}
	if format == "" {
		format = "jpg"
	}
	if size == "" {
		size = "600x600"
	}
	u := artworkURL
	if format != "jpg" && strings.Contains(u, "bb.jpg") {
		u = strings.Replace(u, "bb.jpg", "bb."+format, 1)
	}
	w, h, ok := strings.Cut(size, "x")
	if !ok {
		w, h = size, size
	}
	u = strings.ReplaceAll(u, "{w}x{h}", size)
	u = strings.ReplaceAll(u, "{w}", w)
	u = strings.ReplaceAll(u, "{h}", h)
	u = strings.ReplaceAll(u, "{c}", "bb")
	u = strings.ReplaceAll(u, "-{q}", "")
	u = strings.ReplaceAll(u, "{q}", "80")
	u = strings.ReplaceAll(u, "{f}", format)
	return u
}

// FetchCover downloads the first responsive cover image from artworkURLs,
// trying size first and then standard fallback resolutions.
func (c *Client) FetchCover(ctx context.Context, artworkURLs []string, format, size string) ([]byte, error) {
	if format == "" {
		format = "jpg"
	}
	var lastErr error
	for _, artworkURL := range artworkURLs {
		if artworkURL == "" {
			continue
		}
		for _, coverSize := range coverSizeFallbacks(size) {
			u := FormatArtworkURL(artworkURL, format, coverSize)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				lastErr = err
				continue
			}
			req.Header.Set("User-Agent", defaultUserAgent)
			req.Header.Set("Referer", "https://music.apple.com/")
			resp, err := c.doAppleRequest(ctx, req, false)
			if err != nil {
				lastErr = err
				continue
			}
			data, readErr := func() ([]byte, error) {
				defer resp.Body.Close()
				if resp.StatusCode >= 300 {
					return nil, fmt.Errorf("cover request failed: %s", resp.Status)
				}
				return ReadLimited(resp.Body, maxArtworkBytes)
			}()
			if readErr == nil && len(data) > 0 {
				return data, nil
			}
			lastErr = readErr
		}
	}
	if lastErr == nil {
		return nil, fmt.Errorf("ampapi: no artwork url available")
	}
	return nil, lastErr
}

func coverSizeFallbacks(preferred string) []string {
	defaults := []string{"5000x5000", "3000x3000", "1400x1400", "600x600", "300x300"}
	if preferred == "" {
		return defaults
	}
	out := []string{preferred}
	for _, s := range defaults {
		if s != preferred {
			out = append(out, s)
		}
	}
	return out
}

// EnhancedHLSSatisfiesMaxRate reports whether a catalog enhancedHls master
// playlist already contains an ALAC variant that meets the caller's requested
// ALAC ceiling (maxSampleRate / maxBitDepth, 0 = uncapped), allowing callers
// to skip a serialized wrapper /m3u8 round-trip.
//
// Specifically:
//   - If maxSampleRate is within the web catalog's standard Lossless tier
//     (1..48000 Hz), any ALAC variant within maxSampleRate/maxBitDepth suffices.
//   - If maxSampleRate > 48000 Hz, masterM3U8 suffices when it already advertises
//     an ALAC variant reaching maxSampleRate (and maxBitDepth if specified).
//   - If maxSampleRate <= 0 (uncapped Hi-Res), masterM3U8 suffices only when it
//     already advertises the top 192 kHz / 24-bit ALAC tier (otherwise a device
//     /m3u8 manifest may carry a higher Hi-Res tier omitted from the web catalog).
func EnhancedHLSSatisfiesMaxRate(masterM3U8 string, maxSampleRate, maxBitDepth int) bool {
	variants := hls.ParseAudioMaster(masterM3U8, "https://aod.itunes.apple.com/")
	best, err := hls.SelectAudioVariant(variants, hls.CodecALAC, hls.SelectOptions{
		MaxSampleRate: maxSampleRate,
		MaxBitDepth:   maxBitDepth,
	})
	if err != nil {
		return false
	}
	if maxSampleRate > 0 && maxSampleRate <= webALACMaxSampleRate {
		return true
	}
	wantRate := maxSampleRate
	if wantRate <= 0 {
		wantRate = topHiResSampleRate
	}
	wantBits := maxBitDepth
	if wantBits <= 0 {
		wantBits = topHiResBitDepth
	}
	return best.SampleRate >= wantRate && best.BitDepth >= wantBits
}
