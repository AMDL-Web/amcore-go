package activity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type activityCapture struct {
	mu    sync.Mutex
	posts []map[string]any
	head  []http.Header
}

func (c *activityCapture) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID  string           `json:"client_id"`
		EventType string           `json:"event_type"`
		Data      []map[string]any `json:"data"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	c.mu.Lock()
	c.head = append(c.head, r.Header.Clone())
	for _, e := range body.Data {
		e["client_id"] = body.ClientID
		e["event_type_envelope"] = body.EventType
		c.posts = append(c.posts, e)
	}
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (c *activityCapture) all() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.posts...)
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

func testReporter(cap *activityCapture, endpoint string) *Reporter {
	return New(Config{
		Endpoint:       endpoint,
		HTTPClient:     http.DefaultClient,
		DeveloperToken: func(context.Context) (string, error) { return "dev", nil },
		MediaUserToken: func(context.Context) (string, error) { return "user", nil },
		Storefront:     func(context.Context) (string, error) { return "us", nil },
	})
}

// The reporter turns real player positions into MusicKit's ordered start,
// pause, scrub and natural-end events, with the playing container and full
// duration on each one.
func TestReporterSendsOrderedMusicKitEvents(t *testing.T) {
	cap := &activityCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.serve))
	defer srv.Close()
	r := testReporter(cap, srv.URL)
	song := Song{ID: "1440763351", Duration: 328208 * time.Millisecond, Container: AlbumContainer("1440763349")}

	r.Start(song, 0, false)
	r.Pause(song.ID, 40400*time.Millisecond, song.Duration)
	r.Resume(song, 40400*time.Millisecond)
	r.Seek(song.ID, 48700*time.Millisecond, 308300*time.Millisecond, song.Duration)
	r.End(song.ID, 328208*time.Millisecond, EndNaturalEnd, song.Duration)
	r.Flush(2 * time.Second)

	posts := cap.all()
	if len(posts) != 6 {
		t.Fatalf("%d events, want 6: %+v", len(posts), posts)
	}
	want := []struct {
		typ, reason, hint int
		start, end        int64
	}{
		{EventStart, 0, HintContainerChanged, 0, 0},
		{EventEnd, EndPaused, 0, 0, 40000},
		{EventStart, 0, HintNotSpecified, 40000, 0},
		{EventEnd, EndScrubBegin, 0, 40000, 48000},
		{EventEnd, EndScrubEnd, 0, 48000, 308000},
		{EventEnd, EndNaturalEnd, 0, 308000, 328208},
	}
	for i, w := range want {
		e := posts[i]
		if int(num(e["event-type"])) != w.typ || int(num(e["end-reason-type"])) != w.reason || int(num(e["event-reason-hint-type"])) != w.hint {
			t.Errorf("event %d type/reason/hint: %+v", i, e)
		}
		if num(e["start-position-in-milliseconds"]) != w.start || num(e["end-position-in-milliseconds"]) != w.end {
			t.Errorf("event %d positions: %+v", i, e)
		}
		if num(e["media-duration-in-milliseconds"]) != 328208 || int(num(e["container-type"])) != ContainerAlbum {
			t.Errorf("event %d duration/container: %+v", i, e)
		}
	}
	ids, _ := posts[0]["container-ids"].(map[string]any)
	if ids["album-adam-id"] != "1440763349" || posts[0]["feature-name"] != AlbumFeature {
		t.Errorf("container ids/feature: %+v %v", ids, posts[0]["feature-name"])
	}
}

// Reporting honors the off switch and never invents events for songs without
// a catalog ID.
func TestReporterHonorsEnabledAndCatalogIDs(t *testing.T) {
	cap := &activityCapture{}
	srv := httptest.NewServer(http.HandlerFunc(cap.serve))
	defer srv.Close()
	on := false
	r := New(Config{
		Endpoint:       srv.URL,
		DeveloperToken: func(context.Context) (string, error) { return "dev", nil },
		MediaUserToken: func(context.Context) (string, error) { return "user", nil },
		Enabled:        func() bool { return on },
	})
	song := Song{ID: "1440763351", Duration: time.Second}
	r.Start(song, 0, false)
	r.End(song.ID, time.Second, EndNaturalEnd, song.Duration)
	r.Start(Song{ID: "i.upload", Duration: time.Second}, 0, false)
	r.Flush(100 * time.Millisecond)
	if n := len(cap.all()); n != 0 {
		t.Fatalf("%d events while off or non-catalog", n)
	}
	on = true
	r.Start(song, 0, false)
	r.Flush(2 * time.Second)
	if n := len(cap.all()); n != 1 {
		t.Fatalf("%d events after enabling, want 1", n)
	}
}
