package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// moviePlex is a Plex server with one movie library holding both Dirty
// Grandpa films, Plex's own collection of them and a collection Kometa built
// by genre.
type moviePlex struct {
	mu        sync.Mutex
	uploads   []string // "posters <url>" or "arts <url>", per collection 4001
	refreshed []string
}

func (f *moviePlex) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "plex-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		send := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": v}) }
		switch {
		case r.URL.Path == "/identity":
			send(map[string]any{"machineIdentifier": "movie-machine"})
		case r.URL.Path == "/library/sections":
			send(map[string]any{"Directory": []any{
				map[string]any{"key": "5", "type": "movie", "title": "Movies", "agent": movieIdentifier}}})
		case r.URL.Path == "/library/sections/5/all":
			send(map[string]any{"Metadata": []any{
				map[string]any{"ratingKey": "61", "title": "Dirty Grandpa", "year": 2016, "Guid": []any{map[string]any{"id": "tmdb://291870"}}},
				map[string]any{"ratingKey": "62", "title": "Dirty Grandpa 2", "year": 2018, "Guid": []any{map[string]any{"id": "tmdb://555"}}}}})
		case r.URL.Path == "/library/sections/5/collections":
			send(map[string]any{"Metadata": []any{
				map[string]any{"ratingKey": "4001", "title": "Dirty Grandpa Collection", "childCount": "2",
					"thumb": "/library/collections/4001/composite/1700000000?width=400&height=600"},
				map[string]any{"ratingKey": 4002, "title": "Action Movies", "childCount": 40}}})
		case r.Method == http.MethodPost && (r.URL.Path == "/library/metadata/4001/posters" || r.URL.Path == "/library/metadata/4001/arts"):
			f.mu.Lock()
			f.uploads = append(f.uploads, r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]+" "+r.URL.Query().Get("url"))
			f.mu.Unlock()
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/refresh"):
			f.mu.Lock()
			f.refreshed = append(f.refreshed, r.URL.Path)
			f.mu.Unlock()
		case r.URL.Path == "/photo/:/transcode":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG " + r.URL.Query().Get("url")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *moviePlex) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.uploads...)
}

func movieHarness(t *testing.T) (*harness, *moviePlex) {
	fp := &moviePlex{}
	plexSrv := fp.server(t)
	h := newHarness(t, func(s *settings) {
		s.PlexServers = []plexServer{{Name: "Unlimited-Primary", URL: plexSrv.URL, Token: "plex-token"}}
		s.RefreshPlex = true
	})
	return h, fp
}

func TestNewSetsListsOnlyYourTitles(t *testing.T) {
	h, _ := movieHarness(t)
	out := h.get(t, "/api/new-sets")
	items := out["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("want the two movie sets for titles you have, got %v", items)
	}
	first, second := items[0].(map[string]any), items[1].(map[string]any)
	if first["tmdb"] != "291870" || first["set_id"] != "102" || first["new"] != true {
		t.Errorf("newest first, and made this week: %v", first)
	}
	if second["tmdb"] != "555" || second["set_id"] != "103" || second["new"] != false {
		t.Errorf("an older set that changed isn't new: %v", second)
	}
	if !strings.Contains(out["note"].(string), "busy day") {
		t.Errorf("a shortened day should be mentioned: %v", out["note"])
	}
	// The feed's link to an earlier day pointed elsewhere, so it stopped.
	if hits("/feeds/media-sets/2026-12-06") != 1 || hits("/feeds/media-sets/2026-12-05") != 0 {
		t.Errorf("feed days read: %d, %d", hits("/feeds/media-sets/2026-12-06"), hits("/feeds/media-sets/2026-12-05"))
	}
	// A second visit within minutes doesn't ask Mediux again.
	h.get(t, "/api/new-sets")
	if n := hits("/feeds/media-sets"); n != 1 {
		t.Errorf("the feed should be cached, read %d times", n)
	}
}

func TestCollectionsMatchPlexByName(t *testing.T) {
	h, _ := movieHarness(t)
	out := h.get(t, "/api/collections")
	items := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("only the collection Mediux has should be listed: %v", items)
	}
	c := items[0].(map[string]any)
	if c["mediux_id"] != "9000" || c["movies"].(float64) != 2 {
		t.Fatalf("collection: %v", c)
	}
	place := c["places"].([]any)[0].(map[string]any)
	if place["key"] != "4001" || place["machine"] != "movie-machine" || place["library"] != "Movies" {
		t.Errorf("place: %v", place)
	}
	if out["other"].(float64) != 1 {
		t.Errorf("Kometa's genre collection should be counted as not on Mediux: %v", out["other"])
	}
	// Plex's made-up collection picture comes through the plugin.
	poster := c["poster"].(string)
	if !strings.Contains(poster, "composite") || strings.Contains(poster, "width%3D") {
		t.Fatalf("poster address: %s", poster)
	}
	res, err := http.Get(h.server.URL + poster)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Errorf("collection picture: %s", res.Status)
	}
	// Anything else under /library/collections stays out.
	res, err = http.Get(h.server.URL + "/api/plex-image?s=0&p=/library/collections/4001/children")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a non-image Plex path should be refused, got %s", res.Status)
	}
}

func TestCollectionArtGoesToPlex(t *testing.T) {
	h, fp := movieHarness(t)
	d := h.get(t, "/api/collection-sets?id=9000")
	if d["movies_in_plex"].(float64) != 2 || len(d["places"].([]any)) != 1 {
		t.Fatalf("collection page: %v", d)
	}
	sets := d["sets"].([]any)
	if len(sets) != 1 {
		t.Fatalf("sets: %v", sets)
	}
	s := sets[0].(map[string]any)
	if s["id"] != "77" || s["poster"] == "" || s["background"] == "" || s["creator"] != "BullockBuster" {
		t.Fatalf("set card: %v", s)
	}
	movies := s["movies"].([]any)
	if len(movies) != 2 || movies[0].(map[string]any)["in_plex"] != true {
		t.Fatalf("set movies: %v", movies)
	}

	// Another collection's set is refused.
	raw, _ := json.Marshal(map[string]any{"collection": "9500", "set_id": "77", "col_poster": true})
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/collection-art", strings.NewReader(string(raw)))
	req.Header.Set("X-Mediux-Settings", "1")
	if res := mustDo(t, req); res.StatusCode != http.StatusBadRequest {
		t.Errorf("a set for another collection should be refused, got %s", res.Status)
	}

	out := postJSON(t, h, "/api/collection-art", map[string]any{"collection": "9000", "set_id": "77",
		"col_poster": true, "col_background": true, "movie_posters": true})
	if out["problem"] == true || !strings.Contains(out["status"].(string), "poster and background") {
		t.Fatalf("status: %v", out)
	}
	sent := fp.sent()
	if len(sent) != 2 || !strings.HasPrefix(sent[0], "posters ") || !strings.Contains(sent[0], uuid(30)) ||
		!strings.HasPrefix(sent[1], "arts ") || !strings.Contains(sent[1], uuid(34)) {
		t.Fatalf("Plex should download the set's poster and background: %v", sent)
	}
	if p := h.app.provider.picks.get(typeMovie, "291870"); p == nil || p.PosterSet != "77" || p.BackSet != "" {
		t.Fatalf("movie poster pick: %+v", p)
	}
	if p := h.get(t, "/api/collections")["items"].([]any)[0].(map[string]any)["pick"].(map[string]any); p["set_id"] != "77" || p["col_background"] != true {
		t.Fatalf("collection pick: %v", p)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		fp.mu.Lock()
		n := len(fp.refreshed)
		fp.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("both movies should be refreshed, got %d", n)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Saving the pick only leaves Plex alone.
	out = postJSON(t, h, "/api/collection-art", map[string]any{"collection": "9000", "set_id": "77", "col_poster": true, "no_refresh": true})
	if len(fp.sent()) != 2 || !strings.Contains(out["status"].(string), "next time") {
		t.Errorf("no_refresh should send nothing to Plex: %v %v", fp.sent(), out)
	}

	// Stopping removes the collection pick and the movie picks it made.
	out = postJSON(t, h, "/api/collection-art", map[string]any{"collection": "9000", "set_id": "77", "clear": true})
	if out["pick"] != nil || h.app.ui.colPicks.get("9000") != nil {
		t.Fatalf("collection pick should be gone: %v", out)
	}
	if p := h.app.provider.picks.get(typeMovie, "291870"); p != nil {
		t.Errorf("the movie pick from the collection should be gone: %+v", p)
	}
}

func TestCollectionArtLeavesKeepPlexMoviesAlone(t *testing.T) {
	h, _ := movieHarness(t)
	if err := h.app.provider.picks.put(userPick{Type: typeMovie, TMDB: "555", Title: "Dirty Grandpa 2", KeepPlex: true}); err != nil {
		t.Fatal(err)
	}
	out := postJSON(t, h, "/api/collection-art", map[string]any{"collection": "9000", "set_id": "77", "movie_posters": true, "no_refresh": true})
	if !strings.Contains(out["status"].(string), "1 movie keeps Plex's art") {
		t.Errorf("status: %v", out)
	}
	if p := h.app.provider.picks.get(typeMovie, "555"); p == nil || !p.KeepPlex || p.PosterSet != "" {
		t.Errorf("a movie set to keep Plex art should stay that way: %+v", p)
	}
	if p := h.app.provider.picks.get(typeMovie, "291870"); p == nil || p.PosterSet != "77" {
		t.Errorf("the other movie should get the set: %+v", p)
	}
}

func TestPickWithoutRefreshLeavesPlexAlone(t *testing.T) {
	h, fp := movieHarness(t)
	out := postJSON(t, h, "/api/picks", map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa",
		"poster_set": "102", "no_refresh": true})
	if out["refreshing"] == true || !strings.Contains(out["status"].(string), "next time it refreshes") {
		t.Fatalf("status: %v", out)
	}
	time.Sleep(100 * time.Millisecond)
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.refreshed) != 0 {
		t.Errorf("Plex shouldn't be asked to refresh: %v", fp.refreshed)
	}
}

func TestLibraryLinksOpenInPlex(t *testing.T) {
	h, _ := movieHarness(t)
	for _, x := range h.get(t, "/api/library")["items"].([]any) {
		it := x.(map[string]any)
		place := it["places"].([]any)[0].(map[string]any)
		want := map[string]string{"291870": "61", "555": "62"}[it["tmdb"].(string)]
		if place["machine"] != "movie-machine" || place["key"] != want {
			t.Errorf("%v: place %v", it["title"], place)
		}
	}
}

func TestCollectionPickForAllCanSkipTheRefresh(t *testing.T) {
	h, fp := movieHarness(t)
	out := postJSON(t, h, "/api/picks/collection", map[string]any{"set_id": "77", "poster": true, "no_refresh": true})
	if !strings.Contains(out["status"].(string), "next time it refreshes") {
		t.Fatalf("status: %v", out)
	}
	time.Sleep(100 * time.Millisecond)
	fp.mu.Lock()
	defer fp.mu.Unlock()
	if len(fp.refreshed) != 0 {
		t.Errorf("Plex shouldn't be asked to refresh: %v", fp.refreshed)
	}
}

func TestSettingsPageIsNotStuckBehindPlex(t *testing.T) {
	h := newHarness(t, nil)
	// Plex holds every one of its own lines to Mediux.
	mx := h.app.mediux
	for range cap(mx.sem) {
		mx.sem <- struct{}{}
	}
	t.Cleanup(func() {
		for range cap(mx.sem) {
			<-mx.sem
		}
	})
	done := make(chan map[string]any, 1)
	go func() { done <- h.get(t, "/api/sets?type=movie&q=291870") }()
	select {
	case out := <-done:
		if len(out["sets"].([]any)) == 0 {
			t.Fatalf("sets: %v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the title page waited behind Plex's requests")
	}
}

func TestMediuxTimeoutIsExplained(t *testing.T) {
	status, msg := mediuxProblem(fmt.Errorf("Mediux request failed (/movies/1/sets): %w", context.DeadlineExceeded))
	if status != http.StatusGatewayTimeout || !strings.Contains(msg, "didn't answer in time") {
		t.Errorf("got %d %q", status, msg)
	}
}

func TestMoviePageLinksToItsCollection(t *testing.T) {
	h := newHarness(t, nil)
	out := h.get(t, "/api/sets?type=movie&q=555")
	c, _ := out["collection"].(map[string]any)
	if c["id"] != "9000" || c["title"] != "Dirty Grandpa Collection" {
		t.Fatalf("collection: %v", out["collection"])
	}
	if out := h.get(t, "/api/sets?type=movie&q=291870"); out["collection"] != nil {
		t.Errorf("a movie in no collection should have none: %v", out["collection"])
	}
}

func TestCollectionSetsSayWhichMoviesUseThem(t *testing.T) {
	h, _ := movieHarness(t)
	postJSON(t, h, "/api/picks/collection", map[string]any{"set_id": "77", "poster": true, "no_refresh": true})
	d := h.get(t, "/api/collection-sets?id=9000")
	s := d["sets"].([]any)[0].(map[string]any)
	if s["my_movies"] != float64(2) {
		t.Fatalf("both movies use set 77 through your picks: %v", s["my_movies"])
	}
}
