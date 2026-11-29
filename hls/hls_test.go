package hls

import (
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestParseAttrs(t *testing.T) {
	tests := []struct {
		name, in string
		want     map[string]string
	}{
		{"plain and quoted", `BANDWIDTH=256000,AUDIO="audio-stereo-256"`, map[string]string{"BANDWIDTH": "256000", "AUDIO": "audio-stereo-256"}},
		{"comma inside quotes", `CODECS="mp4a.40.2,alac",AUDIO="a"`, map[string]string{"CODECS": "mp4a.40.2,alac", "AUDIO": "a"}},
		{"equals inside a value", `URI="https://cdn/k?x=1&y=2",METHOD=SAMPLE-AES`, map[string]string{"URI": "https://cdn/k?x=1&y=2", "METHOD": "SAMPLE-AES"}},
		{"spaces around keys and values", ` A = 1 , B="2"`, map[string]string{"A": "1", "B": "2"}},
		{"empty key dropped", `=x,A=1`, map[string]string{"A": "1"}},
		{"empty value kept", `A=,B=""`, map[string]string{"A": "", "B": ""}},
		{"unterminated quote runs to the end", `A="x,B=1`, map[string]string{"A": "x,B=1"}},
		{"empty", ``, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseAttrs(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ParseAttrs(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestResolveURL(t *testing.T) {
	const base = "https://aod.itunes.apple.com/itunes-assets/HLS/master.m3u8?a=1"
	tests := []struct{ name, base, ref, want string }{
		{"absolute ref kept", base, "https://other.example/m.m3u8", "https://other.example/m.m3u8"},
		{"sibling", base, "audio.m3u8", "https://aod.itunes.apple.com/itunes-assets/HLS/audio.m3u8"},
		{"sibling with its own query", base, "audio.m3u8?b=2", "https://aod.itunes.apple.com/itunes-assets/HLS/audio.m3u8?b=2"},
		{"parent dir", base, "../P1/a.mp4", "https://aod.itunes.apple.com/itunes-assets/P1/a.mp4"},
		{"host root", base, "/root.m3u8", "https://aod.itunes.apple.com/root.m3u8"},
		{"unparseable base keeps ref", "://bad", "audio.m3u8", "audio.m3u8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveURL(tt.base, tt.ref); got != tt.want {
				t.Fatalf("ResolveURL(%q, %q) = %q, want %q", tt.base, tt.ref, got, tt.want)
			}
		})
	}
}

func TestGroupBitRate(t *testing.T) {
	tests := []struct {
		group string
		want  int
	}{
		{"audio-stereo-256", 256000},
		{"audio-stereo-256-binaural", 256000},
		{"audio-stereo-128-downmix", 128000},
		{"audio-HE-stereo-64", 64000},
		{"audio-alac-stereo-96000-24", 0},
		{"audio-atmos-2768", 0},
	}
	for _, tt := range tests {
		if got := GroupBitRate(tt.group); got != tt.want {
			t.Errorf("GroupBitRate(%q) = %d, want %d", tt.group, got, tt.want)
		}
	}
}

func TestParseAudioMaster(t *testing.T) {
	const base = "https://cdn.example/hls/master.m3u8"
	tests := []struct {
		name string
		body string
		want []AudioVariant
	}{
		{
			name: "average bandwidth wins and media group gives quality",
			body: `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-96000-24",NAME="ALAC",CHANNELS="2",BIT-DEPTH=24,SAMPLE-RATE=96000
#EXT-X-STREAM-INF:BANDWIDTH=4000000,AVERAGE-BANDWIDTH=3600000,CODECS="alac",AUDIO="audio-alac-stereo-96000-24"
alac/96/media.m3u8
`,
			want: []AudioVariant{{
				URI:        "https://cdn.example/hls/alac/96/media.m3u8",
				Audio:      "audio-alac-stereo-96000-24",
				Codecs:     "alac",
				Bandwidth:  3600000,
				BitDepth:   24,
				SampleRate: 96000,
				Channels:   "2",
			}},
		},
		{
			name: "ALAC sample rate and bit depth fall back to group ID without EXT-X-MEDIA",
			body: "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1500000,CODECS=\"alac\",AUDIO=\"audio-alac-stereo-48000-24\"\nalac48.m3u8\n",
			want: []AudioVariant{{
				URI:        "https://cdn.example/hls/alac48.m3u8",
				Audio:      "audio-alac-stereo-48000-24",
				Codecs:     "alac",
				Bandwidth:  1500000,
				BitDepth:   24,
				SampleRate: 48000,
			}},
		},
		{
			name: "bandwidth without average, no media group, absolute URI",
			body: `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=256000,AUDIO="audio-stereo-256"
https://other.example/aac.m3u8
#EXT-X-STREAM-INF:AUDIO="audio-stereo-64"
aac64.m3u8
`,
			want: []AudioVariant{
				{URI: "https://other.example/aac.m3u8", Audio: "audio-stereo-256", Bandwidth: 256000},
				{URI: "https://cdn.example/hls/aac64.m3u8", Audio: "audio-stereo-64"},
			},
		},
		{
			name: "lower-case quality attributes",
			body: "#EXT-X-MEDIA:GROUP-ID=\"g\",bit_depth=16,sample_rate=44100\n#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"g\"\ng.m3u8\n",
			want: []AudioVariant{{URI: "https://cdn.example/hls/g.m3u8", Audio: "g", Bandwidth: 1, BitDepth: 16, SampleRate: 44100}},
		},
		{
			name: "blank lines and tags between stream and URI with CRLF",
			body: "#EXTM3U\r\n#EXT-X-STREAM-INF:BANDWIDTH=2,AUDIO=\"a\"\r\n\r\n#EXT-X-SOMETHING\r\na.m3u8\r\n",
			want: []AudioVariant{{URI: "https://cdn.example/hls/a.m3u8", Audio: "a", Bandwidth: 2}},
		},
		{
			name: "stray URI lines without stream-inf ignored",
			body: "#EXTM3U\nstray.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=3,AUDIO=\"b\"\nb.m3u8\nafter.m3u8\n",
			want: []AudioVariant{{URI: "https://cdn.example/hls/b.m3u8", Audio: "b", Bandwidth: 3}},
		},
		{name: "no streams", body: "#EXTM3U\n#EXT-X-MEDIA:GROUP-ID=\"g\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseAudioMaster(tt.body, base); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ParseAudioMaster =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

func TestSelectAudioVariantAllCodecsAndAliases(t *testing.T) {
	const atmosMaster = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256-downmix",NAME="songEnhanced",CHANNELS="2/-/DOWNMIX"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256",NAME="songEnhanced",CHANNELS="2"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-256-binaural",NAME="songEnhanced",CHANNELS="2/-/BINAURAL"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-atmos-2768",NAME="songEnhanced",CHANNELS="16/JOC"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-ac3-640",NAME="songEnhanced",CHANNELS="6"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-alac-stereo-44100-24",NAME="songEnhanced",CHANNELS="2",SAMPLE-RATE="44100",BIT-DEPTH="24"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-stereo-128-binaural",NAME="songEnhanced",CHANNELS="2/-/BINAURAL"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-HE-stereo-64",NAME="songEnhanced",CHANNELS="2"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio-HE-stereo-64-binaural",NAME="songEnhanced",CHANNELS="2/-/BINAURAL"
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=261490,BANDWIDTH=279389,CODECS="mp4a.40.2",AUDIO="audio-stereo-256-downmix"
downmix256.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=261817,BANDWIDTH=278324,CODECS="mp4a.40.2",AUDIO="audio-stereo-256"
aac.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=259790,BANDWIDTH=277076,CODECS="mp4a.40.2",AUDIO="audio-stereo-256-binaural"
binaural256.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=770129,BANDWIDTH=770601,CODECS="ec-3",AUDIO="audio-atmos-2768"
atmos.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=640000,BANDWIDTH=645000,CODECS="ac-3",AUDIO="audio-ac3-640"
ac3.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=1447038,BANDWIDTH=1545171,CODECS="alac",AUDIO="audio-alac-stereo-44100-24"
alac44.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=133258,BANDWIDTH=141473,CODECS="mp4a.40.2",AUDIO="audio-stereo-128-binaural"
binaural128.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=73900,BANDWIDTH=84698,CODECS="mp4a.40.5",AUDIO="audio-HE-stereo-64"
he64.m3u8
#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=72814,BANDWIDTH=84937,CODECS="mp4a.40.5",AUDIO="audio-HE-stereo-64-binaural"
hebinaural64.m3u8
`
	variants := ParseAudioMaster(atmosMaster, "https://aod.example/a/master.m3u8")
	for codec, want := range map[string]string{
		CodecALAC:        "audio-alac-stereo-44100-24",
		CodecAAC:         "audio-stereo-256",
		CodecHE:          "audio-HE-stereo-64",
		"he-aac":         "audio-HE-stereo-64",
		CodecAACBinaural: "audio-stereo-256-binaural",
		"binaural":       "audio-stereo-256-binaural",
		CodecAACDownmix:  "audio-stereo-256-downmix",
		"downmix":        "audio-stereo-256-downmix",
		CodecEC3:         "audio-atmos-2768",
		"atmos":          "audio-atmos-2768",
		CodecAC3:         "audio-ac3-640",
	} {
		if !KnownAudioCodec(codec) {
			t.Errorf("KnownAudioCodec(%q) = false", codec)
		}
		got, err := SelectAudioVariant(variants, codec, SelectOptions{})
		if err != nil || got.Audio != want {
			t.Errorf("SelectAudioVariant(%q) = %q, %v; want %q", codec, got.Audio, err, want)
		}
	}

	// Older songs without audio-HE-stereo-* fall back to audio-stereo-64 for HE-AAC.
	older := []AudioVariant{
		{Audio: "audio-stereo-256", Bandwidth: 256000},
		{Audio: "audio-stereo-64", Bandwidth: 64000},
	}
	got, err := SelectAudioVariant(older, CodecHE, SelectOptions{})
	if err != nil || got.Audio != "audio-stereo-64" {
		t.Fatalf("HE-AAC fallback = %+v, %v; want audio-stereo-64", got, err)
	}
	if _, err := SelectAudioVariant(older, CodecALAC, SelectOptions{}); !errors.Is(err, ErrCodecNotFound) {
		t.Fatalf("missing ALAC error = %v, want ErrCodecNotFound", err)
	}
}

func TestSelectAudioVariantALACConstraintsAndImmutability(t *testing.T) {
	variants := []AudioVariant{
		{Audio: "audio-alac-stereo-96000-16", Bandwidth: 4_000_000, SampleRate: 96_000, BitDepth: 16},
		{Audio: "audio-alac-stereo-48000-24", Bandwidth: 5_000_000, SampleRate: 48_000, BitDepth: 24},
		{Audio: "audio-alac-stereo-192000-24", Bandwidth: 9_000_000, SampleRate: 192_000, BitDepth: 24},
	}
	original := append([]AudioVariant(nil), variants...)

	tests := []struct {
		name         string
		opts         SelectOptions
		wantAudio    string
		wantNotFound bool
	}{
		{"unlimited chooses highest bandwidth", SelectOptions{}, "audio-alac-stereo-192000-24", false},
		{"sample rate limit then bandwidth", SelectOptions{MaxSampleRate: 96_000, MaxBitDepth: 24}, "audio-alac-stereo-48000-24", false},
		{"bit depth limit", SelectOptions{MaxBitDepth: 16}, "audio-alac-stereo-96000-16", false},
		{"all filtered", SelectOptions{MaxSampleRate: 44_100, MaxBitDepth: 16}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			selected, err := SelectAudioVariant(variants, CodecALAC, tt.opts)
			if tt.wantNotFound {
				var notFound CodecNotFoundError
				if !errors.As(err, &notFound) || !errors.Is(err, ErrCodecNotFound) || !notFound.NonRetryable() {
					t.Fatalf("error = %v, want non-retryable CodecNotFoundError", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if selected.Audio != tt.wantAudio {
				t.Fatalf("selected = %q, want %q", selected.Audio, tt.wantAudio)
			}
		})
	}
	if !reflect.DeepEqual(variants, original) {
		t.Fatalf("SelectAudioVariant mutated caller's slice")
	}
}

func TestParseMediaPlaylistMultiDRMAndSegments(t *testing.T) {
	const base = "https://cdn.example/hls/alac/media.m3u8"
	const key1 = "skd://itunes.apple.com/p1480208481/c6"
	const keyFuture = "skd://itunes.apple.com/p1480208481/c99"

	t.Run("multi-DRM Widevine and PlayReady keys do not clobber FairPlay", func(t *testing.T) {
		body := `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="` + PrefetchKey + `",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,AAAA",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;charset=UTF-16;base64,BBBB",KEYFORMAT="com.microsoft.playready"
#EXT-X-MAP:URI="P1/song_m.mp4",BYTERANGE="1023@0"
#EXTINF:14.93333,
#EXT-X-BYTERANGE:3287062@1023
P1/song_m.mp4
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="` + key1 + `",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="data:text/plain;base64,CCCC",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXTINF:14.93333,
#EXT-X-BYTERANGE:3100000@3288085
P1/song_m.mp4
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="` + keyFuture + `",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:5.5,
P1/song_m.mp4
`
		got, err := ParseMediaPlaylist(body, base)
		if err != nil {
			t.Fatal(err)
		}
		if got.MediaURI != "https://cdn.example/hls/alac/P1/song_m.mp4" {
			t.Errorf("MediaURI = %q", got.MediaURI)
		}
		if got.HeadLen != 1023 || got.MapRange == nil || got.MapRange.Offset != 0 || got.MapRange.Length != 1023 {
			t.Errorf("MapRange/HeadLen = %+v / %d", got.MapRange, got.HeadLen)
		}
		wantKeys := []string{PrefetchKey, key1, keyFuture}
		if !slices.Equal(got.Keys, wantKeys) {
			t.Errorf("Keys = %q, want %q", got.Keys, wantKeys)
		}
		if math.Abs(got.Duration-35.36666) > 1e-6 {
			t.Errorf("Duration = %v, want 35.36666", got.Duration)
		}
		if len(got.Segments) != 3 {
			t.Fatalf("len(Segments) = %d, want 3", len(got.Segments))
		}
		if got.Segments[0].KeyURI != PrefetchKey || got.Segments[0].ByteRange == nil || got.Segments[0].ByteRange.Offset != 1023 {
			t.Errorf("seg[0] = %+v", got.Segments[0])
		}
		// Crucial regression assertion: Widevine tag after key1 must NOT overwrite seg[1].KeyURI!
		if got.Segments[1].KeyURI != key1 {
			t.Errorf("seg[1].KeyURI = %q, want %q (Widevine tag must not replace FairPlay key)", got.Segments[1].KeyURI, key1)
		}
		if got.Segments[2].KeyURI != keyFuture || got.Segments[2].ByteRange != nil {
			t.Errorf("seg[2] = %+v", got.Segments[2])
		}
	})

	t.Run("untagged skd key accepted and deduplicated", func(t *testing.T) {
		body := "#EXTM3U\n#EXT-X-KEY:URI=\"" + key1 + "\"\n#EXT-X-KEY:URI=\"" + key1 + "\"\n#EXT-X-MAP:URI=\"a.mp4\"\n"
		got, err := ParseMediaPlaylist(body, base)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Keys, []string{PrefetchKey, key1}) {
			t.Errorf("Keys = %q", got.Keys)
		}
	})

	t.Run("METHOD=NONE clears active segment key without polluting Keys", func(t *testing.T) {
		body := "#EXTM3U\n#EXT-X-MAP:URI=\"a.mp4\"\n#EXT-X-KEY:METHOD=NONE\n#EXTINF:2.0,\na.mp4\n"
		got, err := ParseMediaPlaylist(body, base)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Keys, []string{PrefetchKey}) || len(got.Segments) != 1 || got.Segments[0].KeyURI != "" {
			t.Errorf("got = %+v", got)
		}
	})

	t.Run("missing EXT-X-MAP returns ErrNoMediaURI", func(t *testing.T) {
		for _, body := range []string{
			"#EXT-X-KEY:URI=\"" + key1 + "\"\n",
			"#EXT-X-MAP:BYTERANGE=\"1@0\"\n",
		} {
			if _, err := ParseMediaPlaylist(body, base); !errors.Is(err, ErrNoMediaURI) {
				t.Errorf("body %q: err = %v, want ErrNoMediaURI", body, err)
			}
		}
	})
}

func TestParseAACLCMedia(t *testing.T) {
	const base = "https://cdn.example/aac/playlist.m3u8"
	const kidB64 = "AAAAAAAAAAAAAAAAAAAAAA=="

	t.Run("multi-DRM prefers Widevine KEYFORMAT", func(t *testing.T) {
		body := `#EXTM3U
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/P1/c22",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-KEY:METHOD=SAMPLE-AES-CTR,URI="data:text/plain;base64,` + kidB64 + `",KEYFORMAT="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
#EXT-X-MAP:URI="track.mp4",BYTERANGE="800@0"
#EXTINF:10.5,
track.mp4
#EXTINF:9.5,
track.mp4
`
		got, err := ParseAACLCMedia(body, base)
		if err != nil {
			t.Fatal(err)
		}
		if got.MediaURI != "https://cdn.example/aac/track.mp4" || got.HeadLen != 800 {
			t.Errorf("MediaURI/HeadLen = %q / %d", got.MediaURI, got.HeadLen)
		}
		if got.KID != kidB64 || !strings.HasSuffix(got.KeyURI, kidB64) {
			t.Errorf("KeyURI/KID = %q / %q", got.KeyURI, got.KID)
		}
		if math.Abs(got.Duration-20.0) > 1e-6 || len(got.Segments) != 2 {
			t.Errorf("Duration/Segments = %v / %d", got.Duration, len(got.Segments))
		}
	})

	t.Run("missing key or invalid base64 errors", func(t *testing.T) {
		if _, err := ParseAACLCMedia("#EXT-X-MAP:URI=\"a.mp4\"\n", base); !errors.Is(err, ErrNoWidevineKey) {
			t.Errorf("missing key err = %v, want ErrNoWidevineKey", err)
		}
		if _, err := ParseAACLCMedia("#EXT-X-KEY:URI=\"data:text/plain;base64,!!!\"\n#EXT-X-MAP:URI=\"a.mp4\"\n", base); err == nil {
			t.Error("expected base64 error for invalid KID")
		}
	})
}

func TestVideoMasterSelectionAndMedia(t *testing.T) {
	const masterBody = `#EXTM3U
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=100000,RESOLUTION=1080x1080,CODECS="avc1.640028",URI="iframe.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=1200000,AVERAGE-BANDWIDTH=1000000,RESOLUTION=720x720,FRAME-RATE=30.000,CODECS="avc1.64001f"
h264_720.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2500000,AVERAGE-BANDWIDTH=2200000,RESOLUTION=1080x1080,FRAME-RATE=30.000,CODECS="avc1.640028"
h264_1080.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1080x1080,CODECS="hvc1.1.6.L120.90"
hevc_1080.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=2160x2160,CODECS="avc1.640033"
h264_4k.m3u8
`
	vs, err := ParseVideoMaster(masterBody, "https://mvod.example/v/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 4 {
		t.Fatalf("len(vs) = %d, want 4 (iframe ignored)", len(vs))
	}
	if vs[0].URI != "https://mvod.example/v/h264_720.m3u8" || vs[0].FrameRate != 30 || vs[0].Bandwidth != 1000000 {
		t.Errorf("vs[0] = %+v", vs[0])
	}

	// PickVideoByShortSide: prefers avc1 >= 1000px -> 1080x1080 H.264.
	if v, ok := PickVideoByShortSide(vs, 1000); !ok || v.URI != "https://mvod.example/v/h264_1080.m3u8" {
		t.Errorf("PickVideoByShortSide(1000) = %+v, %v", v, ok)
	}
	// When none reaches minShortPx, picks largest H.264.
	if v, ok := PickVideoByShortSide(vs, 4000); !ok || v.Width != 2160 {
		t.Errorf("PickVideoByShortSide(4000) = %+v, %v", v, ok)
	}

	// PickVideoByBounds: target 800x800, max 1920x1920 -> 1080x1080 H.264 (skips 4k & HEVC).
	if v, ok := PickVideoByBounds(vs, 800, 800, 1920, 1920); !ok || v.URI != "https://mvod.example/v/h264_1080.m3u8" {
		t.Errorf("PickVideoByBounds = %+v, %v", v, ok)
	}

	// ParseVideoMedia merges contiguous byte ranges (including implicit offset) and deduplicates Files.
	const videoMedia = `#EXTM3U
#EXT-X-MAP:URI="cover.mp4",BYTERANGE="1000@0"
#EXTINF:2.0,
#EXT-X-BYTERANGE:5000@1000
cover.mp4
#EXTINF:2.0,
#EXT-X-BYTERANGE:4000
cover.mp4
`
	vm, err := ParseVideoMedia(videoMedia, "https://mvod.example/v/h264_1080.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	wantPieces := []VideoPiece{{URI: "https://mvod.example/v/cover.mp4", Offset: 0, Length: 10000}}
	if !reflect.DeepEqual(vm.Pieces, wantPieces) {
		t.Errorf("Pieces = %+v, want %+v", vm.Pieces, wantPieces)
	}
	if !slices.Equal(vm.Files, []string{"https://mvod.example/v/cover.mp4"}) {
		t.Errorf("Files = %q", vm.Files)
	}

	// Encrypted video stream rejected.
	if _, err := ParseVideoMedia("#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"skd://x\"\ncover.mp4\n", "https://mvod.example/v/m.m3u8"); !errors.Is(err, ErrEncryptedStream) {
		t.Errorf("encrypted video err = %v, want ErrEncryptedStream", err)
	}
	if _, err := ParseVideoMedia("#EXTM3U\n", "https://mvod.example/v/m.m3u8"); !errors.Is(err, ErrNoSegments) {
		t.Errorf("empty video err = %v, want ErrNoSegments", err)
	}
}

func TestParseMediaPlaylistImplicitByteRange(t *testing.T) {
	const body = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-MAP:URI="track.mp4",BYTERANGE="1000@0"
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://itunes.apple.com/P000000000/s1/e1",KEYFORMAT="com.apple.streamingkeydelivery"
#EXTINF:4.0,
#EXT-X-BYTERANGE:5000
track.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:4000
track.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:2000@20000
track.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:3000
track.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:1500
other.mp4
#EXT-X-ENDLIST
`
	pl, err := ParseMediaPlaylist(body, "https://cdn.example/a/media.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Segments) != 5 {
		t.Fatalf("got %d segments, want 5", len(pl.Segments))
	}
	want := []struct {
		offset int64
		length int64
	}{
		{1000, 5000},  // immediately follows #EXT-X-MAP 1000@0 on same URI
		{6000, 4000},  // immediately follows seg 0 (1000 + 5000)
		{20000, 2000}, // explicit offset
		{22000, 3000}, // immediately follows seg 2 (20000 + 2000)
		{0, 1500},     // different URI with no prior byte range
	}
	for i, w := range want {
		br := pl.Segments[i].ByteRange
		if br == nil {
			t.Fatalf("seg %d: ByteRange is nil", i)
		}
		if br.Offset != w.offset || br.Length != w.length {
			t.Errorf("seg %d: got %d@%d, want %d@%d", i, br.Length, br.Offset, w.length, w.offset)
		}
	}
}
