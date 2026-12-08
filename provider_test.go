package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// uuid builds a valid Mediux-style asset ID from a small number.
func uuid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func asset(n int) map[string]any {
	return map[string]any{"id": uuid(n), "extension": "jpg", "language": nil, "updatedAt": "2026-01-02T03:04:05Z"}
}

// extraCard adds a new S2E3 title card to the fake Mediux, as if a creator
// had just uploaded it.
var extraCard atomic.Bool

// slowDown makes the fake Mediux answer the next request with 429 and this
// Retry-After (in seconds), as the real one does when asked too often.
var slowDown atomic.Int32

// mediuxHits counts the fake Mediux's requests by path.
var mediuxHits sync.Map

func hits(path string) int32 {
	if n, ok := mediuxHits.Load(path); ok {
		return n.(*atomic.Int32).Load()
	}
	return 0
}

// fakeMediux answers the Mediux API requests the provider sends, and serves
// images like Mediux's image host.
func fakeMediux(t *testing.T) *httptest.Server {
	creator := func(name string) map[string]any { return map[string]any{"id": "c-" + name, "username": name} }
	logo := asset(5)
	logo["extension"] = "png"
	movieSets := map[string]map[string]any{
		"101": {"id": 101, "downloadCount": 50, "creator": creator("LowPriority"),
			"movie": map[string]any{"id": 291870, "poster": asset(1), "backdrop": asset(2)}},
		"102": {"id": 102, "downloadCount": 5, "creator": creator("willtong93"),
			"movie": map[string]any{"id": 291870, "poster": asset(3), "backdrop": asset(4), "logo": logo}},
		"103": {"id": 103, "downloadCount": 99, "creator": creator("MrMagixx"),
			"movie": map[string]any{"id": 291870, "poster": asset(6)}},
	}
	episode := func(n, e int) map[string]any { return map[string]any{"episodeNumber": e, "titlecard": asset(n)} }
	season := func(n, s int, eps ...any) map[string]any {
		return map[string]any{"seasonNumber": s, "poster": asset(n), "episodes": eps}
	}
	// showSet is a set for one show: kind 1 is complete (both seasons, every
	// title card) from an unlisted creator; kind 2 is partial (season 1 only)
	// from the top-priority creator.
	showSet := func(id, show, kind int) map[string]any {
		if kind == 1 {
			s2 := []any{episode(16, 1), episode(17, 2)}
			if extraCard.Load() {
				s2 = append(s2, episode(18, 3))
			}
			return map[string]any{"id": id, "downloadCount": 10, "creator": creator("Someone"),
				"show": map[string]any{"id": show, "poster": asset(10), "backdrop": asset(11), "seasons": []any{
					season(12, 1, episode(14, 1), episode(15, 2)), season(13, 2, s2...)}}}
		}
		return map[string]any{"id": id, "downloadCount": 1, "creator": creator("willtong93"),
			"show": map[string]any{"id": show, "poster": asset(20), "seasons": []any{
				season(21, 1, episode(22, 1), episode(23, 2))}}}
	}
	// Show 194764 (1923) has sets 201 and 202; any other show N has N01 and N02.
	showSetIDs := func(show int) (int, int) {
		if show == 194764 {
			return 201, 202
		}
		return show*100 + 1, show*100 + 2
	}
	summary := func(set map[string]any) map[string]any {
		updated := "2026-01-02T03:04:05Z"
		if extraCard.Load() && set["creator"].(map[string]any)["username"] == "Someone" {
			updated = "2026-03-04T05:06:07Z" // the complete set just changed
		}
		return map[string]any{"id": set["id"], "creator": set["creator"], "downloadCount": set["downloadCount"], "updatedAt": updated}
	}
	structure := []any{
		map[string]any{"seasonNumber": 1, "episodes": []any{map[string]any{"episodeNumber": 1}, map[string]any{"episodeNumber": 2}}},
		map[string]any{"seasonNumber": 2, "episodes": []any{map[string]any{"episodeNumber": 1}, map[string]any{"episodeNumber": 2}, map[string]any{"episodeNumber": 3}}},
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		n, _ := mediuxHits.LoadOrStore(path, &atomic.Int32{})
		n.(*atomic.Int32).Add(1)
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "plex-plugin-mediux/") {
			w.WriteHeader(http.StatusForbidden) // Cloudflare blocks unnamed clients
			return
		}
		if wait := slowDown.Swap(0); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait)))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"data":null,"error":{"code":"rate.limited","message":"Slow down."}}`))
			return
		}
		if r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusForbidden) // Mediux refuses query strings
			return
		}
		reply := func(data any) {
			body, _ := json.Marshal(map[string]any{"data": data})
			tag := fmt.Sprintf(`"%x"`, sha256.Sum256(body))
			w.Header().Set("ETag", tag)
			if r.Header.Get("If-None-Match") == tag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = w.Write(body)
		}
		replyMeta := func(data, meta any) {
			body, _ := json.Marshal(map[string]any{"data": data, "meta": meta})
			_, _ = w.Write(body)
		}
		notFound := func() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"data":null,"error":{"code":"resource.notFound","message":"The requested resource was not found."}}`))
		}
		parts := strings.Split(strings.Trim(path, "/"), "/")
		num := func(i int) int {
			if i >= len(parts) {
				return -1
			}
			v, err := strconv.Atoi(parts[i])
			if err != nil {
				return -1
			}
			return v
		}
		switch {
		case strings.HasPrefix(path, "/assets/original/") || strings.HasPrefix(path, "/assets/jpg/"):
			w.Header().Set("Content-Type", "image/"+strings.TrimPrefix(path[strings.LastIndexByte(path, '.'):], "."))
			_, _ = w.Write([]byte("image " + path))
		case path == "/config":
			reply(map[string]any{"languages": []any{}})
		case path == "/movies/291870/sets":
			reply([]any{summary(movieSets["101"]), summary(movieSets["102"]), summary(movieSets["103"])})
		case len(parts) == 2 && parts[0] == "movie-set" && movieSets[parts[1]] != nil:
			reply(movieSets[parts[1]])
		case path == "/movies/291870":
			reply(map[string]any{"id": 291870, "title": "Dirty Grandpa", "year": 2016, "releaseDate": "2016-01-22", "collection": nil})
		case path == "/movies/555":
			reply(map[string]any{"id": 555, "title": "Dirty Grandpa 2", "year": 2018,
				"collection": map[string]any{"id": 9000, "title": "Dirty Grandpa Collection"}})
		case path == "/collections/9000/sets":
			reply([]any{map[string]any{"id": 77, "creator": creator("BullockBuster"), "downloadCount": 3, "updatedAt": "2026-01-02T03:04:05Z"}})
		case path == "/collection-set/77":
			reply(map[string]any{"id": 77, "creator": creator("BullockBuster"), "downloadCount": 3,
				"collection": map[string]any{"id": 9000, "title": "Dirty Grandpa Collection", "poster": asset(30), "backdrop": asset(34), "movies": []any{
					map[string]any{"id": 291870, "title": "Dirty Grandpa", "year": 2016, "poster": asset(31), "backdrop": asset(32)},
					map[string]any{"id": 555, "title": "Dirty Grandpa 2", "year": 2018, "poster": asset(33)},
				}}})
		case len(parts) == 3 && parts[0] == "shows" && parts[2] == "sets" && num(1) > 0:
			a, b := showSetIDs(num(1))
			reply([]any{summary(showSet(a, num(1), 1)), summary(showSet(b, num(1), 2))})
		case len(parts) == 2 && parts[0] == "show-set" && num(1) > 0:
			id := num(1)
			switch {
			case id == 201 || id == 202:
				reply(showSet(id, 194764, id-200))
			case id%100 == 1 || id%100 == 2:
				reply(showSet(id, id/100, id%100))
			default:
				notFound()
			}
		case len(parts) == 2 && parts[0] == "shows" && num(1) > 0:
			title := "Show"
			if num(1) == 194764 {
				title = "1923"
			}
			reply(map[string]any{"id": num(1), "title": title, "year": 2022, "firstAirDate": "2022-12-18", "seasons": structure})
		case len(parts) == 3 && parts[0] == "shows" && parts[1] == "tvdb":
			tmdbByTVDB := map[string]string{"416491": "194764", "71173": "501", "73545": "1972"}
			if id, ok := tmdbByTVDB[parts[2]]; ok {
				http.Redirect(w, r, srv.URL+"/shows/"+id, http.StatusFound)
				return
			}
			notFound()
		case path == "/collections/9000":
			reply(map[string]any{"id": 9000, "title": "Dirty Grandpa Collection", "year": 2016, "movies": []any{
				map[string]any{"id": 291870, "title": "Dirty Grandpa", "year": 2016},
				map[string]any{"id": 555, "title": "Dirty Grandpa 2", "year": 2018},
				map[string]any{"id": 999, "title": "Dirty Grandpa 3", "year": 2031}}})
		case path == "/collections/chunks/0":
			reply([]any{
				// The same name twice: the lower ID wins every time.
				map[string]any{"id": 9500, "title": "Dirty Grandpa Collection", "year": 2020, "hasSets": true},
				map[string]any{"id": 9000, "title": "Dirty Grandpa Collection", "year": 2016, "hasSets": true},
				map[string]any{"id": 9200, "title": "Action Movies", "hasSets": false},
			})
		case path == "/feeds/media-sets" || path == "/feeds/media-sets/2026-12-06":
			now := time.Now().UTC()
			entry := func(kind string, id int, entity string, eid int, title string, created, updated time.Time) map[string]any {
				return map[string]any{"kind": kind, "id": id, "title": "", "creator": creator("willtong93"),
					"createdAt": created.Format(time.RFC3339Nano), "updatedAt": updated.Format(time.RFC3339Nano),
					"entity": map[string]any{"kind": entity, "id": eid, "title": title, "year": 2016}}
			}
			if path == "/feeds/media-sets" {
				replyMeta([]any{
					entry("movieSet", 102, "movie", 291870, "Dirty Grandpa", now.Add(-2*time.Hour), now.Add(-time.Hour)),
					entry("showSet", 99901, "show", 424242, "Not Yours", now, now),
					entry("collectionSet", 77, "collection", 9000, "Dirty Grandpa Collection", now, now),
				}, map[string]any{"date": now.Format("2006-01-02"), "previous": "/feeds/media-sets/2026-12-06"})
				return
			}
			// An earlier day: an old set changed, and a "previous" link that
			// isn't Mediux's own address is never followed.
			replyMeta([]any{
				entry("movieSet", 103, "movie", 555, "Dirty Grandpa 2", now.AddDate(0, -2, 0), now.Add(-30*time.Hour)),
			}, map[string]any{"date": "2026-12-06", "truncated": true, "previous": "https://example.com/feeds/media-sets/2026-12-05"})
		case path == "/movies" || path == "/shows" || path == "/users" || path == "/collections":
			reply([]any{map[string]any{"chunk": 0, "path": path + "/chunks/0", "itemCount": 3, "updatedAt": "2026-01-02T03:04:05Z"}})
		case path == "/movies/chunks/0":
			reply([]any{
				map[string]any{"id": 1, "title": "Dirty Grandpa Returns", "year": 2030, "hasSets": false},
				map[string]any{"id": 291870, "title": "Dirty Grandpa", "year": 2016, "hasSets": true},
				map[string]any{"id": 555, "title": "Dirty Grandpa 2", "year": 2018, "hasSets": true},
			})
		case path == "/shows/chunks/0":
			reply([]any{map[string]any{"id": 194764, "title": "1923", "year": 2022, "hasSets": true}})
		case path == "/users/chunks/0":
			reply([]any{
				map[string]any{"username": "MrMagixx", "contentCounts": map[string]any{"sets": 10}},
				map[string]any{"username": "willtong93", "contentCounts": map[string]any{"sets": 40}},
				map[string]any{"username": "BillWill", "contentCounts": map[string]any{"sets": 90}},
			})
		case len(parts) == 2 && parts[0] == "assets":
			reply(map[string]any{"id": parts[1], "extension": "png"})
		case len(parts) == 3 && (parts[2] == "sets" || parts[1] == "tvdb"):
			notFound() // titles Mediux doesn't have
		case len(parts) == 2 && parts[0] == "movies" && num(1) > 0:
			notFound()
		default:
			t.Errorf("unexpected Mediux request %s", path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	return srv
}

func fakeTVmaze() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]any{
			map[string]any{"show": map[string]any{"name": "1923", "premiered": "2022-12-18", "externals": map[string]any{"thetvdb": 416491}}},
			map[string]any{"show": map[string]any{"name": "Battlestar Galactica", "premiered": "1978-09-17", "externals": map[string]any{"thetvdb": 71173}}},
			map[string]any{"show": map[string]any{"name": "Battlestar Galactica", "premiered": "2004-10-18", "externals": map[string]any{"thetvdb": 73545}}},
		})
	}))
}

type harness struct {
	server   *httptest.Server
	store    *settingsStore
	activity *activityLog
	app      *app
}

func newHarness(t *testing.T, edit func(*settings)) *harness {
	t.Helper()
	mx, tv := fakeMediux(t), fakeTVmaze()
	t.Cleanup(mx.Close)
	t.Cleanup(tv.Close)
	store, err := loadSettings(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.get()
	s.ApplyMode = "all" // most tests check the artwork rules themselves
	s.PriorityCreators = []string{"willtong93"}
	s.ExcludedCreators = []string{"MrMagixx"}
	if edit != nil {
		edit(&s)
	}
	if err := store.save(s); err != nil {
		t.Fatal(err)
	}
	extraCard.Store(false)
	slowDown.Store(0)
	mediuxHits.Clear()
	oldHost := imageHost
	imageHost = mx.URL
	t.Cleanup(func() { imageHost = oldHost })
	a := newApp(store, t.TempDir())
	a.mediux.endpoint = mx.URL
	a.ids.tvmaze = tv.URL
	mux := a.mux
	activity := a.activity
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &harness{srv, store, activity, a}
}

func (h *harness) post(t *testing.T, path string, body any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	res, err := http.Post(h.server.URL+path, "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, res)
}

func (h *harness) get(t *testing.T, path string) map[string]any {
	t.Helper()
	res, err := http.Get(h.server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, res)
}

func decode(t *testing.T, res *http.Response) map[string]any {
	t.Helper()
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("status %d: %v", res.StatusCode, err)
	}
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %v", res.StatusCode, out)
	}
	return out
}

func metadata(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	mc := out["MediaContainer"].(map[string]any)
	var items []map[string]any
	for _, x := range mc["Metadata"].([]any) {
		items = append(items, x.(map[string]any))
	}
	return items
}

var uuidIn = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// assetOf finds the Mediux image ID in an image address, direct or relayed.
func assetOf(url any) string {
	s, _ := url.(string)
	return uuidIn.FindString(s)
}

func TestMovieMatchUsesFileNameTagAndCreatorPriority(t *testing.T) {
	h := newHarness(t, nil)
	out := h.post(t, "/movies/library/metadata/matches", map[string]any{
		"type": 1, "title": "Dirty Grandpa", "year": 2016,
		"filename": "Dirty Grandpa (2016) {tmdb-291870}{edition-Unrated} [Bluray-1080p].mkv",
	})
	items := metadata(t, out)
	if len(items) != 1 {
		t.Fatalf("want 1 item, got %v", items)
	}
	m := items[0]
	if m["ratingKey"] != "tmdb-291870" || m["type"] != "movie" {
		t.Fatalf("unexpected item %v", m)
	}
	for _, field := range []string{"title", "originallyAvailableAt", "year", "summary"} {
		if _, ok := m[field]; ok {
			t.Errorf("artwork-only item must not send %s", field)
		}
	}
	// willtong93 is prioritized, so set 102 wins over the more popular 101.
	if assetOf(m["thumb"]) != uuid(3) || assetOf(m["art"]) != uuid(4) {
		t.Errorf("poster/background = %v / %v, want set 102", m["thumb"], m["art"])
	}
	// Images pass through this container by default, with quality and version.
	if u := m["thumb"].(string); !strings.HasPrefix(u, h.server.URL+"/img/"+uuid(3)+"?") || !strings.Contains(u, "key=jpg") || !strings.Contains(u, "v=20260102030405") {
		t.Errorf("image URL should be relayed with quality and version: %v", m["thumb"])
	}
}

func TestMovieExclusionsAndGallery(t *testing.T) {
	h := newHarness(t, nil)
	out := h.get(t, "/movies/library/metadata/tmdb-291870/images")
	mc := out["MediaContainer"].(map[string]any)
	var posters []string
	for _, x := range mc["Image"].([]any) {
		img := x.(map[string]any)
		if img["type"] == "coverPoster" {
			posters = append(posters, assetOf(img["url"]))
		}
	}
	// MrMagixx is excluded; willtong93 first, then the rest by popularity.
	if strings.Join(posters, ",") != uuid(3)+","+uuid(1) {
		t.Errorf("gallery posters = %v", posters)
	}
}

func TestMovieTitleFallbackNeedsExactTitle(t *testing.T) {
	h := newHarness(t, nil)
	items := metadata(t, h.post(t, "/movies/library/metadata/matches", map[string]any{"type": 1, "title": "Dirty Grandpa", "year": 2016, "filename": "Dirty Grandpa.mkv"}))
	if len(items) != 1 || items[0]["ratingKey"] != "tmdb-291870" {
		t.Fatalf("title search should pick the exact title: %v", items)
	}
	items = metadata(t, h.post(t, "/movies/library/metadata/matches", map[string]any{"type": 1, "title": "Dirty", "year": 2016, "filename": "Dirty.mkv"}))
	if len(items) != 0 {
		t.Fatalf("partial title must not match: %v", items)
	}
}

func TestOnlyPriorityCreators(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.OnlyPriority = true; s.PriorityCreators = []string{"nobody"} })
	items := metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))
	if _, ok := items[0]["thumb"]; ok {
		t.Fatalf("no prioritized creator has art, so no poster should be sent: %v", items[0])
	}
}

func TestShowMatchByTitleWithChildren(t *testing.T) {
	h := newHarness(t, nil)
	items := metadata(t, h.post(t, "/tv/library/metadata/matches", map[string]any{
		"type": 2, "title": "1923", "includeChildren": 1,
		"filename": "Season 02/1923 (2022) - S02E07 - A Dream and a Memory.mkv",
	}))
	if len(items) != 1 || items[0]["ratingKey"] != "tmdb-194764" {
		t.Fatalf("show match: %v", items)
	}
	kids := items[0]["Children"].(map[string]any)["Metadata"].([]any)
	if len(kids) != 2 {
		t.Fatalf("want 2 seasons, got %d", len(kids))
	}
}

func TestSeasonAndTitleCardConsistency(t *testing.T) {
	cases := []struct {
		name               string
		mode, missing      string
		s2Poster, s2e1Card string // "" means no Mediux image (Plex keeps its own)
		s1Poster           string
	}{
		{"complete set first", modeMostComplete, "Fallback", uuid(13), uuid(16), uuid(12)},
		{"creator first, fall back for gaps", modeCreatorPriority, "Fallback", uuid(13), uuid(16), uuid(21)},
		{"creator first, keep existing for gaps", modeCreatorPriority, "KeepExisting", "", "", uuid(21)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, func(s *settings) {
				s.SeasonConsistency, s.TitlecardConsistency, s.MissingArtwork = c.mode, c.mode, c.missing
			})
			s1 := metadata(t, h.post(t, "/tv/library/metadata/matches", map[string]any{"type": 3, "parentTitle": "1923", "index": 1, "includeChildren": 1}))[0]
			if assetOf(s1["thumb"]) != c.s1Poster {
				t.Errorf("season 1 poster = %v, want %v", s1["thumb"], c.s1Poster)
			}
			s2 := metadata(t, h.post(t, "/tv/library/metadata/matches", map[string]any{"type": 3, "parentTitle": "1923", "index": 2, "includeChildren": 1}))[0]
			if assetOf(s2["thumb"]) != c.s2Poster {
				t.Errorf("season 2 poster = %v, want %v", s2["thumb"], c.s2Poster)
			}
			eps := s2["Children"].(map[string]any)["Metadata"].([]any)
			if len(eps) != 3 {
				t.Fatalf("season 2 should list 3 episodes from the show structure, got %d", len(eps))
			}
			e1 := eps[0].(map[string]any)
			if e1["index"].(float64) != 1 || assetOf(e1["thumb"]) != c.s2e1Card {
				t.Errorf("S2E1 card = %v, want %v", e1["thumb"], c.s2e1Card)
			}
			if _, ok := eps[2].(map[string]any)["thumb"]; ok {
				t.Errorf("S2E3 has no Mediux card, so none should be sent")
			}
		})
	}
}

func TestTVKeysAndGrandchildrenPaging(t *testing.T) {
	h := newHarness(t, nil)
	out := h.get(t, "/tv/library/metadata/tmdb-194764/grandchildren?X-Plex-Container-Start=2&X-Plex-Container-Size=2")
	mc := out["MediaContainer"].(map[string]any)
	if mc["totalSize"].(float64) != 5 || mc["size"].(float64) != 2 {
		t.Fatalf("paging: %v", mc)
	}
	ep := metadata(t, h.get(t, "/tv/library/metadata/tmdb-194764-s1e2"))[0]
	if ep["type"] != "episode" || ep["grandparentRatingKey"] != "tmdb-194764" || ep["parentRatingKey"] != "tmdb-194764-s1" {
		t.Fatalf("episode item: %v", ep)
	}
}

func TestSettingsBlockCrossSite(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"priority_creators":["a","A","b"],"excluded_creators":[],"season_consistency":"MostComplete","titlecard_consistency":"MostComplete","missing_artwork":"Fallback","quality":"original","image_delivery":"direct","cache_hours":6}`
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/settings", strings.NewReader(body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("post without the settings header should be refused, got %d", res.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, h.server.URL+"/api/settings", strings.NewReader(body))
	req.Header.Set("X-Mediux-Settings", "1")
	out := decode(t, mustDo(t, req))
	if _, ok := out["api_token"]; ok {
		t.Fatalf("Mediux needs no key any more, so none is reported: %v", out)
	}
	if s := h.store.get(); len(s.PriorityCreators) != 2 || s.Quality != "original" {
		t.Fatalf("saved settings: %+v", s)
	}
}

func mustDo(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestTagParsing(t *testing.T) {
	cases := []struct{ file, tmdb, tvdb string }{
		{"Dirty Grandpa (2016) {tmdb-291870}{edition-Unrated}.mkv", "291870", ""},
		{"Show [tmdbid-123] - S01E01.mkv", "123", ""},
		{"Show {tvdb-416491} - S01E01.mkv", "", "416491"},
		{"Season 02/1923 (2022) - S02E07 - A Dream.mkv", "", ""},
	}
	for _, c := range cases {
		tm, tv := tagIDs(hints{Filename: c.file})
		if tm != c.tmdb || tv != c.tvdb {
			t.Errorf("%s: got %q %q", c.file, tm, tv)
		}
	}
	if title, year := splitYear("1923 (2022)", 0); title != "1923" || year != 2022 {
		t.Errorf("splitYear: %q %d", title, year)
	}
}

func TestSettingsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	store, _ := loadSettings(dir)
	s := store.get()
	s.PriorityCreators, s.CacheHours = []string{"x"}, 3
	if err := store.save(s); err != nil {
		t.Fatal(err)
	}
	again, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if g := again.get(); g.CacheHours != 3 || g.PriorityCreators[0] != "x" {
		t.Fatalf("reloaded %+v", g)
	}
	_ = time.Now
}

func TestSameTitleShowsFromDifferentYearsStayApart(t *testing.T) {
	h := newHarness(t, nil)
	match := func(kind int, file string) any {
		body := map[string]any{"type": kind, "filename": file}
		if kind == 2 {
			body["title"] = "Battlestar Galactica"
		} else {
			body["parentTitle"], body["index"] = "Battlestar Galactica", 1
		}
		items := metadata(t, h.post(t, "/tv/library/metadata/matches", body))
		if len(items) != 1 {
			t.Fatalf("%s: %v", file, items)
		}
		return items[0]["ratingKey"]
	}
	if got := match(2, "Season 01/Battlestar Galactica (1978) - S01E01.mkv"); got != "tmdb-501" {
		t.Errorf("1978 show = %v", got)
	}
	if got := match(3, "Season 01/Battlestar Galactica (2004) - S01E01.mkv"); got != "tmdb-1972-s1" {
		t.Errorf("2004 season must not reuse the 1978 lookup, got %v", got)
	}
	if got := match(3, "Season 01/Battlestar Galactica (1978) - S01E02.mkv"); got != "tmdb-501-s1" {
		t.Errorf("1978 season = %v", got)
	}
}

// writeAuraDB creates a minimal AURA.db with the tables the provider reads.
func writeAuraDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE MediaItems (id INTEGER PRIMARY KEY, tmdb_id TEXT, library_title TEXT, type TEXT, title TEXT, year INTEGER)`,
		`CREATE TABLE SavedItems (tmdb_id TEXT, library_title TEXT, poster_set_id TEXT, poster_selected BOOLEAN,
			backdrop_selected BOOLEAN, season_poster_selected BOOLEAN, special_season_poster_selected BOOLEAN,
			titlecard_selected BOOLEAN, last_downloaded TEXT)`,
		`CREATE TABLE ImageFiles (image_id TEXT, image_type TEXT, image_season_number INTEGER, image_episode_number INTEGER,
			poster_set_id TEXT, item_tmdb_id TEXT)`,
		`INSERT INTO MediaItems VALUES (1, '291870', 'Movies', 'movie', 'Dirty Grandpa', 2016), (2, '194764', 'TV Shows', 'show', '1923', 2022)`,
		// Movie: poster from LowPriority's set, although willtong93 is prioritized.
		`INSERT INTO SavedItems VALUES ('291870', 'Movies', 'set-a', 1, 0, 0, 0, 0, '2026-01-01')`,
		`INSERT INTO ImageFiles VALUES ('` + uuid(1) + `', 'poster', NULL, NULL, 'set-a', '291870')`,
		// Show: season 1 poster and S1E1 card from the "complete" set, not willtong93's.
		`INSERT INTO SavedItems VALUES ('194764', 'TV Shows', 'complete', 0, 0, 1, 0, 1, '2026-01-02')`,
		`INSERT INTO ImageFiles VALUES ('` + uuid(12) + `', 'season_poster', 1, NULL, 'complete', '194764'),
			('` + uuid(14) + `', 'titlecard', 1, 1, 'complete', '194764')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestAuraPicksWinOverCreatorPriority(t *testing.T) {
	path := t.TempDir() + "/AURA.db"
	writeAuraDB(t, path)
	h := newHarness(t, func(s *settings) {
		s.AuraDB = path
		s.SeasonConsistency, s.TitlecardConsistency = modeCreatorPriority, modeCreatorPriority
	})
	movie := metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if assetOf(movie["thumb"]) != uuid(1) {
		t.Errorf("movie poster should be the AURA pick, got %v", movie["thumb"])
	}
	if assetOf(movie["art"]) != uuid(2) {
		t.Errorf("background should come from the AURA poster's set, got %v", movie["art"])
	}
	s1 := metadata(t, h.get(t, "/tv/library/metadata/tmdb-194764-s1?includeChildren=1"))[0]
	if assetOf(s1["thumb"]) != uuid(12) {
		t.Errorf("season 1 poster should be the AURA pick, got %v", s1["thumb"])
	}
	eps := s1["Children"].(map[string]any)["Metadata"].([]any)
	if got := assetOf(eps[0].(map[string]any)["thumb"]); got != uuid(14) {
		t.Errorf("S1E1 card should be the AURA pick, got %v", got)
	}
	// Not pinned: S1E2 still follows creator priority (willtong93's set).
	if got := assetOf(eps[1].(map[string]any)["thumb"]); got != uuid(23) {
		t.Errorf("S1E2 card should follow creator priority, got %v", got)
	}
	out := h.get(t, "/api/aura")
	if st := out["status"].(map[string]any); st["movies"].(float64) != 1 || st["shows"].(float64) != 1 {
		t.Errorf("AURA status: %v", st)
	}
}

func TestMissingAuraDatabaseIsHarmless(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.AuraDB = "/nowhere/AURA.db" })
	movie := metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if assetOf(movie["thumb"]) != uuid(3) {
		t.Errorf("without AURA, creator priority applies: %v", movie["thumb"])
	}
	if st := h.get(t, "/api/aura")["status"].(map[string]any); st["found"] != false {
		t.Errorf("status should say not found: %v", st)
	}
}

// fakePlex records refresh requests for the watcher test.
type fakePlex struct {
	mu           sync.Mutex
	refreshed    []string
	edits        []string // library edit queries, in order
	switchedBack bool     // zMediux TV now reports the Plex Series agent
}

func (f *fakePlex) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "plex-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"friendlyName": "Unlimited-Primary"}})
		case r.URL.Path == "/library/sections":
			// Like real Plex: a library's "agent" names only the Primary
			// (Plex Series); the group says whether Mediux Artwork is in it.
			f.mu.Lock()
			group := "7"
			if f.switchedBack {
				group = "2"
			}
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Directory": []any{
				map[string]any{"key": "1", "type": "show", "title": "zMediux TV", "agent": "tv.plex.agents.series", "metadataAgentProviderGroupId": group},
				map[string]any{"key": "2", "type": "artist", "title": "Music", "agent": "tv.plex.agents.music"},
				// The same show in a library still on Plex Series: never touched.
				map[string]any{"key": "3", "type": "show", "title": "TV Shows", "agent": "tv.plex.agents.series", "metadataAgentProviderGroupId": 2}}}})
		case r.URL.Path == "/media/providers/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"MetadataAgentProvider": []any{
				map[string]any{"id": "1", "identifier": "tv.plex.agents.series"},
				map[string]any{"id": 9, "identifier": tvIdentifier}}}})
		case r.URL.Path == "/media/providers/metadata/group":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"MetadataAgentProviderGroup": []any{
				map[string]any{"id": 2, "title": "Plex Series", "primaryIdentifier": "tv.plex.agents.series",
					"MetadataAgentProviderGroupItem": []any{map[string]any{"metadataAgentProviderId": "1"}}},
				map[string]any{"id": "7", "title": "Mediux Artwork (TV)", "primaryIdentifier": "tv.plex.agents.series",
					"MetadataAgentProviderGroupItem": []any{map[string]any{"metadataAgentProviderId": "9"}, map[string]any{"metadataAgentProviderId": 1}}}}}})
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/3/all":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{
				map[string]any{"ratingKey": "333", "guid": "plex://show/x", "Guid": []any{map[string]any{"id": "tmdb://194764"}}}}}})
		case r.Method == http.MethodGet && r.URL.Path == "/library/sections/1/all":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{
				// Real Plex sends both "guid" (one plex:// string) and "Guid" (a list).
				map[string]any{"ratingKey": "777", "guid": "plex://show/5d9c086c46115600200aa2fe",
					"title": "1923", "year": 2022, "thumb": "/library/metadata/777/thumb/9", "addedAt": 1700000000,
					"Guid": []any{map[string]any{"id": "imdb://tt1"}, map[string]any{"id": "tmdb://194764"}}},
				map[string]any{"ratingKey": "778", "guid": "plex://show/b", "title": "Unknown Show", "year": 2020,
					"Guid": []any{map[string]any{"id": "tmdb://424242"}}}}}})
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/refresh"):
			f.mu.Lock()
			f.refreshed = append(f.refreshed, r.URL.Path)
			f.mu.Unlock()
		case r.Method == http.MethodPut && r.URL.Path == "/library/sections/1/all":
			f.mu.Lock()
			f.edits = append(f.edits, r.URL.RawQuery)
			f.mu.Unlock()
		case r.URL.Path == "/library/metadata/777/children":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{
				map[string]any{"ratingKey": "801", "index": 1, "thumb": "/library/metadata/801/thumb/1"},
				map[string]any{"ratingKey": "802", "index": 2, "thumb": "/library/metadata/802/thumb/1"}}}})
		case r.URL.Path == "/library/metadata/777":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{map[string]any{
				"title": "1923", "thumb": "/library/metadata/777/thumb/9", "art": "/library/metadata/777/art/9",
				"Field": []any{map[string]any{"name": "thumb", "locked": true}},
				"Label": []any{map[string]any{"tag": "Overlay"}}}}}})
		case r.URL.Path == "/library/metadata/333":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{map[string]any{
				"title": "1923", "thumb": "/library/metadata/333/thumb/1", "art": "/library/metadata/333/art/1"}}}})
		case r.URL.Path == "/photo/:/transcode":
			if !strings.HasPrefix(r.URL.Query().Get("url"), "/library/metadata/") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG fake"))
		case r.URL.Path == "/library/metadata/777/allLeaves":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"Metadata": []any{
				map[string]any{"ratingKey": "901"}, map[string]any{"ratingKey": "902"}, map[string]any{"ratingKey": "903"}}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestWatcherRefreshesPlexAndPostsToDiscordOnNewArtwork(t *testing.T) {
	fp := &fakePlex{}
	plexSrv := fp.server(t)
	var posts atomic.Int32
	var lastPost string
	var postMu sync.Mutex
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		postMu.Lock()
		lastPost = string(raw)
		postMu.Unlock()
		posts.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hook.Close)

	h := newHarness(t, func(s *settings) {
		s.PlexServers = []plexServer{{Name: "Unlimited-Primary", URL: plexSrv.URL, Token: "plex-token"}}
		s.DiscordWebhook = "https://discord.com/api/webhooks/1/abc"
	})
	// Plex scans the show: the watcher records what it was given.
	metadata(t, h.post(t, "/tv/library/metadata/matches", map[string]any{"type": 2, "title": "1923", "includeChildren": 1}))

	ctx := context.Background()
	if n := h.app.watch.checkDue(ctx, true); n != 0 {
		t.Fatalf("nothing changed on Mediux yet, but %d titles were flagged", n)
	}
	// A creator uploads the S2E3 title card.
	extraCard.Store(true)
	if n := h.app.watch.checkDue(ctx, true); n != 1 {
		t.Fatalf("want 1 title with new artwork, got %d", n)
	}
	if len(fp.refreshed) != 1 || fp.refreshed[0] != "/library/metadata/777/refresh" {
		t.Fatalf("Plex refreshes: %v", fp.refreshed)
	}
	// Send the queued Discord message to the test webhook.
	if err := h.app.discord.send(ctx, hook.URL, h.app.discord.queue); err != nil {
		t.Fatal(err)
	}
	postMu.Lock()
	if !strings.Contains(lastPost, "S2E3") || !strings.Contains(lastPost, "Unlimited-Primary") {
		t.Errorf("Discord message should name the new card and the server: %s", lastPost)
	}
	postMu.Unlock()

	// Changing your own creator order is not "new artwork": no refresh, no message.
	s := h.store.get()
	s.PriorityCreators = []string{"Someone"}
	if err := h.store.save(s); err != nil {
		t.Fatal(err)
	}
	if n := h.app.watch.checkDue(ctx, true); n != 0 {
		t.Fatalf("a settings change must not count as new artwork, got %d", n)
	}
	if len(fp.refreshed) != 1 {
		t.Fatalf("no extra Plex refreshes expected: %v", fp.refreshed)
	}
}

func TestPlexTokensAndWebhookAreKeptAndHidden(t *testing.T) {
	h := newHarness(t, func(s *settings) {
		s.PlexServers = []plexServer{{Name: "Main", URL: "http://10.0.0.5:32400", Token: "secret-plex"}}
		s.DiscordWebhook = "https://discord.com/api/webhooks/1/abc"
	})
	got := h.get(t, "/api/settings")
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "secret-plex") || strings.Contains(string(raw), "webhooks/1/abc") {
		t.Fatalf("secrets leaked to the page: %s", raw)
	}
	if got["discord_configured"] != true || got["plex_servers"].([]any)[0].(map[string]any)["has_token"] != true {
		t.Fatalf("page should know secrets are set: %s", raw)
	}
	// Save the page's view back (blank secrets) and check they are kept.
	got["plex_servers"] = []any{map[string]any{"name": "Main", "url": "http://10.0.0.5:32400/"}}
	body, _ := json.Marshal(got)
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/settings", strings.NewReader(string(body)))
	req.Header.Set("X-Mediux-Settings", "1")
	decode(t, mustDo(t, req))
	s := h.store.get()
	if s.PlexServers[0].Token != "secret-plex" || s.DiscordWebhook == "" {
		t.Fatalf("secrets not kept: %+v", s)
	}
	// Correcting the address with the token left blank keeps the token too.
	got["plex_servers"] = []any{map[string]any{"name": "Main", "url": "http://10.0.0.5:32401"}}
	body, _ = json.Marshal(got)
	req, _ = http.NewRequest(http.MethodPost, h.server.URL+"/api/settings", strings.NewReader(string(body)))
	req.Header.Set("X-Mediux-Settings", "1")
	decode(t, mustDo(t, req))
	if s := h.store.get(); s.PlexServers[0].Token != "secret-plex" || s.PlexServers[0].URL != "http://10.0.0.5:32401" {
		t.Fatalf("token lost when the address changed: %+v", s.PlexServers)
	}
}

func TestDescribeSlots(t *testing.T) {
	got := describeSlots([]string{"poster", "s2", "s2e5", "s2e6"})
	if got != "poster; season posters 2; title cards S2E5, S2E6" {
		t.Errorf("got %q", got)
	}
}

func savePick(t *testing.T, h *harness, body map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/picks", strings.NewReader(string(raw)))
	req.Header.Set("X-Mediux-Settings", "1")
	return decode(t, mustDo(t, req))
}

func TestPagePickBeatsAuraAndCreatorPriority(t *testing.T) {
	path := t.TempDir() + "/AURA.db"
	writeAuraDB(t, path)
	h := newHarness(t, func(s *settings) {
		s.AuraDB = path
		s.TitlecardConsistency, s.MissingArtwork = modeMostComplete, "KeepExisting"
		s.SeasonConsistency = modeCreatorPriority // rules alone would say willtong93's set
	})
	// AURA pinned set 101's poster; pick MrMagixx's set 103 on the page. He is
	// excluded, but a set you pick yourself still applies.
	savePick(t, h, map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa", "poster_set": "103"})
	movie := metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if assetOf(movie["thumb"]) != uuid(6) {
		t.Errorf("page pick should win over AURA: %v", movie["thumb"])
	}

	// Title cards: the rules would take the complete set, AURA pinned S1E1
	// from it too; the page pick is willtong93's partial set.
	savePick(t, h, map[string]any{"type": "show", "tmdb": "194764", "title": "1923", "titlecard_set": "202"})
	s1 := metadata(t, h.get(t, "/tv/library/metadata/tmdb-194764-s1?includeChildren=1"))[0]
	eps := s1["Children"].(map[string]any)["Metadata"].([]any)
	if got := assetOf(eps[0].(map[string]any)["thumb"]); got != uuid(22) {
		t.Errorf("S1E1 should come from the picked set, got %v", got)
	}
	// Season 2 isn't in the picked set: it follows the rules (complete set).
	s2 := metadata(t, h.get(t, "/tv/library/metadata/tmdb-194764-s2?includeChildren=1"))[0]
	e := s2["Children"].(map[string]any)["Metadata"].([]any)[0].(map[string]any)
	if assetOf(e["thumb"]) != uuid(16) {
		t.Errorf("S2E1 should fall back to the rules, got %v", e["thumb"])
	}

	// The title page lists every set and shows the saved pick.
	sets := h.get(t, "/api/sets?type=show&q=194764")
	if n := len(sets["sets"].([]any)); n != 2 {
		t.Errorf("want 2 sets listed, got %d", n)
	}
	if sets["pick"].(map[string]any)["titlecard_set"] != "202" {
		t.Errorf("saved pick not reported: %v", sets["pick"])
	}

	// With AURA pinning the S1 season poster from the complete set, the page
	// reports that set as the one in use for season posters.
	if auto := sets["auto"].(map[string]any); auto["season_set"] != "201" {
		t.Errorf("AURA's season set should show as in use: %v", auto)
	}

	// Clearing every part removes the pick.
	savePick(t, h, map[string]any{"type": "show", "tmdb": "194764"})
	if items := h.get(t, "/api/picks")["items"].([]any); len(items) != 1 {
		t.Errorf("only the movie pick should remain, got %v", items)
	}
}

func TestSavingAPickUnlocksAndRefreshesPlex(t *testing.T) {
	fp := &fakePlex{}
	plexSrv := fp.server(t)
	h := newHarness(t, func(s *settings) {
		s.PlexServers = []plexServer{{Name: "Unlimited-Primary", URL: plexSrv.URL, Token: "plex-token"}}
		s.ReplaceLocked = true
	})
	savePick(t, h, map[string]any{"type": "show", "tmdb": "194764", "title": "1923", "season_set": "202"})
	deadline := time.Now().Add(3 * time.Second)
	for {
		fp.mu.Lock()
		done := len(fp.refreshed) > 0
		fp.mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	fp.mu.Lock()
	refreshed, edits := append([]string(nil), fp.refreshed...), append([]string(nil), fp.edits...)
	fp.edits = nil
	fp.mu.Unlock()
	if len(refreshed) != 1 || refreshed[0] != "/library/metadata/777/refresh" {
		t.Fatalf("only the custom-agent library may be refreshed: %v", refreshed)
	}
	all := strings.Join(edits, "\n")
	if strings.Contains(all, "333") {
		t.Fatalf("a library on Plex Series must never be unlocked: %s", all)
	}
	for _, want := range []string{"type=2", "id=777", "thumb.locked=0", "label%5B%5D.tag.tag-=Overlay",
		"type=3", "id=801%2C802", "type=4", "id=901%2C902%2C903"} {
		if !strings.Contains(all, want) {
			t.Errorf("unlock edits missing %q in:\n%s", want, all)
		}
	}
	// If zMediux TV is switched back to Plex Series after the index was built,
	// a pick must not unlock anything there.
	fp.mu.Lock()
	fp.switchedBack = true
	fp.edits, fp.refreshed = nil, nil
	fp.mu.Unlock()
	savePick(t, h, map[string]any{"type": "show", "tmdb": "194764", "title": "1923", "season_set": "201"})
	time.Sleep(300 * time.Millisecond)
	fp.mu.Lock()
	if len(fp.edits) != 0 || len(fp.refreshed) != 0 {
		t.Errorf("a library now on Plex Series must not be unlocked or refreshed: %v %v", fp.edits, fp.refreshed)
	}
	fp.switchedBack = false
	fp.mu.Unlock()

	// Without the option, nothing is unlocked.
	s := h.store.get()
	s.ReplaceLocked = false
	_ = h.store.save(s)
	res, err := h.app.plexAPI.refresh(context.Background(), s.PlexServers, typeShow, "194764", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.describe(); got != "refreshed in Plex: Unlimited-Primary; skipped TV Shows on Unlimited-Primary (not on a Mediux agent)" {
		t.Errorf("log text: %q", got)
	}
	fp.mu.Lock()
	edits = append([]string(nil), fp.edits...)
	fp.mu.Unlock()
	if len(edits) != 0 {
		t.Errorf("nothing should be unlocked without the option: %v", edits)
	}
}

func TestPlexNowShowsCurrentArtworkThroughTheContainer(t *testing.T) {
	fp := &fakePlex{}
	plexSrv := fp.server(t)
	h := newHarness(t, func(s *settings) {
		s.PlexServers = []plexServer{{Name: "Unlimited-Primary", URL: plexSrv.URL, Token: "plex-token"}}
	})
	out := h.get(t, "/api/plex-current?type=show&tmdb=194764")
	servers := out["servers"].([]any)
	if len(servers) != 2 {
		t.Fatalf("want both libraries holding the show, got %v", out)
	}
	cur := servers[0].(map[string]any)
	other := servers[1].(map[string]any)
	if cur["library"] != "zMediux TV" || cur["custom"] != true || other["library"] != "TV Shows" || other["custom"] != false {
		t.Fatalf("the Mediux-agent library should come first, then the other: %v", servers)
	}
	if other["error"] != nil || !strings.Contains(fmt.Sprint(other["poster"]), "%2Flibrary%2Fmetadata%2F333%2Fthumb") {
		t.Fatalf("the second library's own artwork should be shown: %v", other)
	}
	if cur["locked"] != true || cur["overlay"] != true || len(cur["seasons"].([]any)) != 2 {
		t.Fatalf("current artwork: %v", cur)
	}
	poster := cur["poster"].(string)
	if !strings.HasPrefix(poster, "/api/plex-image?") || strings.Contains(poster, "plex-token") {
		t.Fatalf("poster should go through the container without the token: %s", poster)
	}
	res, err := http.Get(h.server.URL + poster)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("relayed image: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	// Only Plex library artwork can be relayed.
	res, err = http.Get(h.server.URL + "/api/plex-image?s=0&w=100&h=100&p=%2Fsystem%2Fsettings")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-library path should be refused, got %d", res.StatusCode)
	}
}

func TestCollectionPickCoversEveryMovie(t *testing.T) {
	h := newHarness(t, nil)
	// An existing pick for one movie keeps its other parts.
	if err := h.app.provider.picks.put(userPick{Type: typeMovie, TMDB: "555", Title: "Dirty Grandpa 2", BackSet: "101"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"set_id": "77", "poster": true, "background": true})
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/picks/collection", strings.NewReader(string(raw)))
	req.Header.Set("X-Mediux-Settings", "1")
	out := decode(t, mustDo(t, req))
	if !strings.Contains(out["status"].(string), "2 movies") {
		t.Fatalf("status: %v", out)
	}
	store := h.app.provider.picks
	if p := store.get(typeMovie, "291870"); p == nil || p.PosterSet != "77" || p.BackSet != "77" {
		t.Fatalf("Dirty Grandpa pick: %+v", p)
	}
	// The second movie has no collection background, so its own stays.
	if p := store.get(typeMovie, "555"); p == nil || p.PosterSet != "77" || p.BackSet != "101" {
		t.Fatalf("Dirty Grandpa 2 pick: %+v", p)
	}
}

// fakePMS answers /identity as one Plex server.
func fakePMS(t *testing.T, machine string) (*httptest.Server, string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/identity" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("X-Plex-Token") != "" {
			t.Errorf("a server token was sent to an address before it proved to be that server")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": map[string]any{"machineIdentifier": machine}})
	}))
	t.Cleanup(srv.Close)
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	return srv, port
}

func TestSignInWithPlexFindsReachableServers(t *testing.T) {
	primary, _ := fakePMS(t, "machine-primary")
	_, hostPort := fakePMS(t, "machine-streamstead")
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close() // nothing listens here any more

	pinChecks := 0
	plexTV := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Client-Identifier") == "" {
			t.Errorf("plex.tv call without a client identifier: %s", r.URL)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/pins":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "code": "abcd"})
		case r.URL.Path == "/api/v2/pins/42":
			pinChecks++
			token := ""
			if pinChecks > 1 { // signed in on the second check
				token = "user-token"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"authToken": token})
		case r.URL.Path == "/api/v2/resources":
			if r.Header.Get("X-Plex-Token") != "user-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			atoi := func(s string) int { n, _ := strconv.Atoi(s); return n }
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"name": "Unlimited-Primary", "provides": "server", "clientIdentifier": "machine-primary",
					"accessToken": "primary-token", "owned": true,
					"connections": []any{map[string]any{"uri": primary.URL, "port": 1, "local": true}}},
				// Like Streamstead: its local address doesn't answer from the
				// container, but the extra host route on the same port does.
				map[string]any{"name": "Streamstead", "provides": "server", "clientIdentifier": "machine-streamstead",
					"accessToken": "streamstead-token", "owned": true,
					"connections": []any{map[string]any{"uri": closedURL, "port": atoi(hostPort), "local": true}}},
				// A decoy whose address is really another server: must be rejected.
				map[string]any{"name": "Decoy", "provides": "server", "clientIdentifier": "machine-decoy",
					"accessToken": "decoy-token", "owned": true,
					"connections": []any{map[string]any{"uri": primary.URL, "port": 1, "local": true}}},
				map[string]any{"name": "A phone", "provides": "client,player", "clientIdentifier": "phone"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(plexTV.Close)

	h := newHarness(t, nil)
	h.app.auth.plexTV = plexTV.URL
	h.app.auth.extraHosts = []string{"127.0.0.1"}

	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/plex-auth/start", strings.NewReader("{}"))
	req.Header.Set("X-Mediux-Settings", "1")
	start := decode(t, mustDo(t, req))
	session := start["session"].(string)
	if !strings.HasPrefix(start["url"].(string), "https://app.plex.tv/auth#?") || !strings.Contains(start["url"].(string), "code=abcd") {
		t.Fatalf("sign-in link: %v", start["url"])
	}
	if d := h.get(t, "/api/plex-auth/check?session="+session); d["done"] != false {
		t.Fatalf("should still be waiting: %v", d)
	}
	d := h.get(t, "/api/plex-auth/check?session="+session)
	if d["done"] != true {
		t.Fatalf("should be signed in: %v", d)
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "-token") {
		t.Fatalf("tokens must not reach the page: %s", raw)
	}
	got := map[string]string{}
	for _, x := range d["servers"].([]any) {
		f := x.(map[string]any)
		u, _ := f["url"].(string)
		got[f["name"].(string)] = u
	}
	if got["Unlimited-Primary"] != primary.URL {
		t.Errorf("primary should use its local address: %v", got)
	}
	if got["Streamstead"] != "http://127.0.0.1:"+hostPort {
		t.Errorf("Streamstead should be found through the extra host route: %v", got)
	}
	if got["Decoy"] != "" {
		t.Errorf("an address answering as another server must be rejected: %v", got)
	}
	if _, ok := got["A phone"]; ok {
		t.Errorf("non-servers must not be listed")
	}

	body, _ := json.Marshal(map[string]any{"session": session, "machines": []string{"machine-primary", "machine-streamstead"}})
	req, _ = http.NewRequest(http.MethodPost, h.server.URL+"/api/plex-auth/add", strings.NewReader(string(body)))
	req.Header.Set("X-Mediux-Settings", "1")
	decode(t, mustDo(t, req))
	tokens := map[string]string{}
	for _, srv := range h.store.get().PlexServers {
		tokens[srv.Name] = srv.Token
	}
	if len(tokens) != 2 || tokens["Unlimited-Primary"] != "primary-token" || tokens["Streamstead"] != "streamstead-token" {
		t.Fatalf("saved servers: %+v", h.store.get().PlexServers)
	}

	// Signing in again updates the same entries instead of adding copies.
	req, _ = http.NewRequest(http.MethodPost, h.server.URL+"/api/plex-auth/add", strings.NewReader(string(body)))
	req.Header.Set("X-Mediux-Settings", "1")
	decode(t, mustDo(t, req))
	if n := len(h.store.get().PlexServers); n != 2 {
		t.Fatalf("re-adding should update, not duplicate: %+v", h.store.get().PlexServers)
	}
	// A different server with a taken name gets its own entry.
	h.app.auth.mu.Lock()
	for _, sess := range h.app.auth.sessions {
		sess.servers = append(sess.servers, foundServer{Machine: "machine-other", Name: "Streamstead", URL: "http://10.0.0.9:32400", token: "other-token"})
	}
	h.app.auth.mu.Unlock()
	body, _ = json.Marshal(map[string]any{"session": session, "machines": []string{"machine-other"}})
	req, _ = http.NewRequest(http.MethodPost, h.server.URL+"/api/plex-auth/add", strings.NewReader(string(body)))
	req.Header.Set("X-Mediux-Settings", "1")
	decode(t, mustDo(t, req))
	names := []string{}
	for _, srv := range h.store.get().PlexServers {
		names = append(names, srv.Name)
	}
	if strings.Join(names, ",") != "Streamstead,Unlimited-Primary,Streamstead (2)" {
		t.Fatalf("names: %v", names)
	}
}

func TestLibraryMergesServersAndChecksMediux(t *testing.T) {
	fp := &fakePlex{}
	plexSrv := fp.server(t)
	h := newHarness(t, func(s *settings) {
		s.PlexServers = []plexServer{{Name: "Unlimited-Primary", URL: plexSrv.URL, Token: "plex-token"}}
	})
	out := h.get(t, "/api/library")
	items := out["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("want 2 titles (1923 in two libraries is one title), got %v", items)
	}
	var show map[string]any
	for _, x := range items {
		if x.(map[string]any)["tmdb"] == "194764" {
			show = x.(map[string]any)
		}
	}
	places := show["places"].([]any)
	if show["title"] != "1923" || show["year"].(float64) != 2022 || len(places) != 2 {
		t.Fatalf("1923 should be listed once with both libraries: %v", show)
	}
	if !strings.Contains(show["poster"].(string), "777") {
		t.Errorf("the poster should come from the Mediux-agent library: %v", show["poster"])
	}
	// The first answer already says a check is running, so the page follows it.
	if a := out["availability"].(map[string]any); a["running"] != true || a["total"].(float64) != 2 {
		t.Fatalf("the check should be reported as running from the start: %v", a)
	}
	// The background Mediux check fills in artwork counts.
	deadline := time.Now().Add(3 * time.Second)
	var counts map[string]any
	for time.Now().Before(deadline) {
		d := h.get(t, "/api/library/art")
		counts = d["counts"].(map[string]any)
		if len(counts) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if counts["show:194764"] != float64(1) || counts["show:424242"] != float64(0) {
		t.Fatalf("artwork counts: %v", counts)
	}
}

func TestTitleMatchIgnoresLeadingThe(t *testing.T) {
	list := []titleMatch{{ID: "1", Title: "The Terminal List", Date: "2022-07-01"}}
	if got := pickTitle(list, "terminal list", 0); got != "1" {
		t.Errorf("\"terminal list\" should match \"The Terminal List\", got %q", got)
	}
	years := []titleMatch{{ID: "a", Title: "Matrix", Date: "1973-01-01"}, {ID: "b", Title: "The Matrix", Date: "1999-03-31"}}
	if got := pickTitle(years, "The Matrix", 1999); got != "b" {
		t.Errorf("the year should still pick the right film, got %q", got)
	}
}

func postJSON(t *testing.T, h *harness, path string, body any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.server.URL+path, strings.NewReader(string(raw)))
	req.Header.Set("X-Mediux-Settings", "1")
	return decode(t, mustDo(t, req))
}

func TestReviewModeOnlyApprovedTitlesGetArt(t *testing.T) {
	// An AURA pick counts as approved (the sample AURA.db pins both titles).
	path := t.TempDir() + "/AURA.db"
	writeAuraDB(t, path)
	ha := newHarness(t, func(s *settings) { s.ApplyMode = "approved"; s.AuraDB = path })
	if m := metadata(t, ha.get(t, "/movies/library/metadata/tmdb-291870"))[0]; m["thumb"] == nil {
		t.Errorf("an AURA-picked title is approved: %v", m)
	}
	// Ignoring AURA's pick here sends the title back to review...
	dg := []any{map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa"}}
	postJSON(t, ha, "/api/review/ignore-aura", map[string]any{"ignore": true, "items": dg})
	if m := metadata(t, ha.get(t, "/movies/library/metadata/tmdb-291870"))[0]; m["thumb"] != nil {
		t.Errorf("an ignored AURA pick must not apply: %v", m)
	}
	if sets := ha.get(t, "/api/sets?type=movie&q=291870"); sets["aura"] != false || sets["aura_ignored"] != true {
		t.Errorf("the picker should say AURA's pick is ignored: aura=%v ignored=%v", sets["aura"], sets["aura_ignored"])
	}
	// ...and saving sets for the title later keeps it ignored.
	savePick(t, ha, map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa", "background_set": "102"})
	if p := ha.app.provider.picks.get(typeMovie, "291870"); p == nil || p.AuraIgnored == "" {
		t.Errorf("saving a pick dropped the AURA ignore: %+v", p)
	}
	savePick(t, ha, map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa"})
	// Using it again brings AURA's pick back.
	postJSON(t, ha, "/api/review/ignore-aura", map[string]any{"ignore": false, "items": dg})
	if m := metadata(t, ha.get(t, "/movies/library/metadata/tmdb-291870"))[0]; m["thumb"] == nil {
		t.Errorf("AURA's pick should apply again: %v", m)
	}
	if p := ha.app.provider.picks.get(typeMovie, "291870"); p != nil {
		t.Errorf("nothing left to remember for the title: %+v", p)
	}

	h := newHarness(t, func(s *settings) { s.ApplyMode = "approved" })

	// Not approved yet: Plex keeps its own art, and the Log says why.
	movie := metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if _, ok := movie["thumb"]; ok {
		t.Fatalf("an unapproved title must get no Mediux art: %v", movie)
	}
	if got := h.activity.recent()[0]; got.Result != "to review" {
		t.Errorf("log should say it waits for review: %+v", got)
	}
	// Shows wait too: no season poster without approval.
	if s1 := metadata(t, h.get(t, "/tv/library/metadata/tmdb-194764-s1"))[0]; s1["thumb"] != nil {
		t.Errorf("an unapproved show must get no season poster: %v", s1)
	}

	// The provider's choice, for comparing on the Library tab.
	ch := h.get(t, "/api/review/choices?keys=movie:291870")["choices"].(map[string]any)
	if c := ch["movie:291870"].(map[string]any); c["creator"] != "willtong93" || !strings.Contains(c["poster"].(string), uuid(3)) {
		t.Errorf("provider's choice: %v", c)
	}
	// For a show it covers every part: background, season posters, title cards.
	sh := h.get(t, "/api/review/choices?keys=show:194764")["choices"].(map[string]any)["show:194764"].(map[string]any)
	if sh["poster"] == nil || sh["background"] == nil || sh["seasons"] == nil || sh["cards"] == nil || sh["card"] == nil {
		t.Errorf("a show's preview should show every part: %v", sh)
	}

	// Approving saves that choice as the pick, and Plex now gets it.
	out := postJSON(t, h, "/api/review/approve", map[string]any{"items": []any{
		map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa", "year": 2016}}})
	if out["approved"].(float64) != 1 {
		t.Fatalf("approve: %v", out)
	}
	if p := h.app.provider.picks.get(typeMovie, "291870"); p == nil || p.PosterSet != "102" || p.BackSet != "102" {
		t.Fatalf("approved pick: %+v", p)
	}
	movie = metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if assetOf(movie["thumb"]) != uuid(3) {
		t.Errorf("approved title should get its art: %v", movie["thumb"])
	}

	// Keep Plex art wins, even after approving and even in all-titles mode.
	postJSON(t, h, "/api/review/keep-plex", map[string]any{"keep": true, "items": []any{
		map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa"}}})
	s := h.store.get()
	s.ApplyMode = "all"
	_ = h.store.save(s)
	movie = metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if _, ok := movie["thumb"]; ok {
		t.Fatalf("keep Plex art must win: %v", movie)
	}
	// Undo: back to the normal rules.
	postJSON(t, h, "/api/review/keep-plex", map[string]any{"keep": false, "items": []any{
		map[string]any{"type": "movie", "tmdb": "291870", "title": "Dirty Grandpa"}}})
	movie = metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if _, ok := movie["thumb"]; !ok {
		t.Errorf("after undo, all-titles mode gives art again: %v", movie)
	}
}

func TestSavingSettingsKeepsFieldsNotSent(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.ApplyMode = "approved"; s.WatchHours = 6 })
	postJSON(t, h, "/api/settings", map[string]any{"cache_hours": 3})
	s := h.store.get()
	if s.ApplyMode != "approved" || s.WatchHours != 6 || s.CacheHours != 3 {
		t.Fatalf("fields not sent must keep their values: %+v", s)
	}
}

func TestFooterReportsUpdates(t *testing.T) {
	newRev := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "anon"})
		case strings.HasSuffix(r.URL.Path, "/manifests/latest"):
			_ = json.NewEncoder(w).Encode(map[string]any{"manifests": []any{
				map[string]any{"digest": "sha256:img", "platform": map[string]any{"os": "linux", "architecture": runtime.GOARCH}}}})
		case strings.HasSuffix(r.URL.Path, "/manifests/sha256:img"):
			_ = json.NewEncoder(w).Encode(map[string]any{"config": map[string]any{"digest": "sha256:cfg"}})
		case strings.HasSuffix(r.URL.Path, "/blobs/sha256:cfg"):
			_ = json.NewEncoder(w).Encode(map[string]any{"config": map[string]any{"Labels": map[string]any{
				"org.opencontainers.image.revision": newRev, "org.opencontainers.image.created": "2026-10-25T06:02:54Z"}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(reg.Close)
	old := version
	t.Cleanup(func() { version = old })

	h := newHarness(t, nil)
	h.app.updates().registry = reg.URL
	version = "main-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	v := h.get(t, "/api/version")
	if v["update_available"] != true || v["latest"] != "bbbbbbb" || v["short"] != "aaaaaaa" {
		t.Fatalf("an older build should see the update: %v", v)
	}
	version = "main-" + newRev
	if v := h.get(t, "/api/version"); v["update_available"] != false {
		t.Fatalf("the latest build is up to date: %v", v)
	}
}

func TestTitleMissingFromMediuxIsNotAnError(t *testing.T) {
	h := newHarness(t, nil)
	// Mediux answers 404 for a title it doesn't have; the provider must find
	// no sets, not fail.
	b, err := h.app.mediux.artwork(context.Background(), typeMovie, "999999")
	if err != nil {
		t.Fatalf("a title Mediux doesn't have should not be an error: %v", err)
	}
	if len(b.Sets) != 0 {
		t.Errorf("want no sets, got %d", len(b.Sets))
	}
}

func TestDirectDeliveryUsesMediuxImageAddresses(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.ImageDelivery = "direct" })
	m := metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if m["thumb"] != imageHost+"/assets/jpg/"+uuid(3)+".jpg" {
		t.Errorf("optimized poster = %v", m["thumb"])
	}
	var logo string
	for _, x := range m["Image"].([]any) {
		if img := x.(map[string]any); img["type"] == "clearLogo" {
			logo = img["url"].(string)
		}
	}
	if logo != imageHost+"/assets/original/"+uuid(5)+".png" {
		t.Errorf("logos keep their original file for transparency: %v", logo)
	}
	h = newHarness(t, func(s *settings) { s.ImageDelivery = "direct"; s.Quality = "original" })
	m = metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	if m["thumb"] != imageHost+"/assets/original/"+uuid(3)+".jpg" {
		t.Errorf("original poster = %v", m["thumb"])
	}
}

func TestRelayFetchesTheRightFile(t *testing.T) {
	h := newHarness(t, func(s *settings) { s.Quality = "original" })
	m := metadata(t, h.get(t, "/movies/library/metadata/tmdb-291870"))[0]
	get := func(u string) (string, string) {
		t.Helper()
		res, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d %s", u, res.StatusCode, body)
		}
		return res.Header.Get("Content-Type"), string(body)
	}
	if !strings.Contains(m["thumb"].(string), "ext=jpg") {
		t.Fatalf("an original relayed image should carry its file type: %v", m["thumb"])
	}
	if _, body := get(m["thumb"].(string)); body != "image /assets/original/"+uuid(3)+".jpg" {
		t.Errorf("relayed original came from %q", body)
	}
	if _, body := get(h.server.URL + "/img/" + uuid(3) + "?key=jpg&v=1"); body != "image /assets/jpg/"+uuid(3)+".jpg" {
		t.Errorf("relayed JPEG came from %q", body)
	}
	// An address from before images carried their file type: the type is looked up.
	if ct, body := get(h.server.URL + "/img/" + uuid(7) + "?v=1"); body != "image /assets/original/"+uuid(7)+".png" || ct != "image/png" {
		t.Errorf("old relayed address came from %q (%s)", body, ct)
	}
	res, err := http.Get(h.server.URL + "/img/not-an-id")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("only Mediux image IDs are relayed, got %d", res.StatusCode)
	}
}

func TestUnchangedSetsAreNotReadAgain(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	if _, err := h.app.mediux.artwork(ctx, typeShow, "194764"); err != nil {
		t.Fatal(err)
	}
	if hits("/show-set/201") != 1 || hits("/shows/194764/sets") != 1 {
		t.Fatalf("first look: sets list %d, set %d", hits("/shows/194764/sets"), hits("/show-set/201"))
	}
	// Asked again: the list is checked, but sets that didn't change aren't read.
	h.app.mediux.forget(typeShow, "194764")
	if _, err := h.app.mediux.artwork(ctx, typeShow, "194764"); err != nil {
		t.Fatal(err)
	}
	if hits("/shows/194764/sets") != 2 || hits("/show-set/201") != 1 {
		t.Fatalf("second look: sets list %d, set %d", hits("/shows/194764/sets"), hits("/show-set/201"))
	}
	// A creator adds a title card: only that set is read again.
	extraCard.Store(true)
	h.app.mediux.forget(typeShow, "194764")
	b, err := h.app.mediux.artwork(ctx, typeShow, "194764")
	if err != nil {
		t.Fatal(err)
	}
	if hits("/show-set/201") != 2 || hits("/show-set/202") != 1 {
		t.Fatalf("after the change: set 201 %d, set 202 %d", hits("/show-set/201"), hits("/show-set/202"))
	}
	found := false
	for _, s := range b.Sets {
		for _, a := range s.Art {
			found = found || a.ID == uuid(18)
		}
	}
	if !found {
		t.Error("the new title card should be in the artwork")
	}
}

func TestMediuxSlowDownIsWaitedOut(t *testing.T) {
	h := newHarness(t, nil)
	slowDown.Store(1) // the next request: wait one second
	start := time.Now()
	b, err := h.app.mediux.artwork(context.Background(), typeMovie, "291870")
	if err != nil || len(b.Sets) != 3 {
		t.Fatalf("a short pause should be waited out: %v, %d sets", err, len(b.Sets))
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Errorf("the request should have waited for Mediux")
	}
}

func TestLongMediuxPauseFailsAndShowsOnOverview(t *testing.T) {
	h := newHarness(t, nil)
	slowDown.Store(600) // ten minutes
	_, err := h.app.mediux.artwork(context.Background(), typeMovie, "291870")
	if err == nil || !strings.Contains(err.Error(), "slow down") {
		t.Fatalf("a long pause should fail requests until it's over: %v", err)
	}
	// Other requests don't reach Mediux during the pause.
	before := hits("/shows/194764/sets")
	if _, err := h.app.mediux.artwork(context.Background(), typeShow, "194764"); err == nil {
		t.Error("requests during the pause should fail")
	}
	if hits("/shows/194764/sets") != before {
		t.Error("nothing should be sent to Mediux during the pause")
	}
	st := h.get(t, "/api/status")
	if mx := st["mediux"].(map[string]any); mx["paused_until"] == nil {
		t.Errorf("the Overview should show the pause: %v", mx)
	}
}

func TestCreatorSearchUsesTheDirectory(t *testing.T) {
	h := newHarness(t, nil)
	out := h.get(t, "/api/creators?q=will")
	got := fmt.Sprint(out["items"])
	// Names starting with the text come first, then the busiest creators.
	if got != "[willtong93 BillWill]" {
		t.Errorf("creator search = %s", got)
	}
}

func TestCollectionSetsReachTheirMovies(t *testing.T) {
	h := newHarness(t, nil)
	b, err := h.app.mediux.artwork(context.Background(), typeMovie, "555")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Sets) != 1 || b.Sets[0].ID != "77" || b.Sets[0].Collection != "Dirty Grandpa Collection" {
		t.Fatalf("movie 555 should get the collection set: %+v", b.Sets)
	}
	if art := b.Sets[0].Art; len(art) != 1 || art[0].ID != uuid(33) || art[0].Kind != kindPoster {
		t.Errorf("only this movie's own collection art: %+v", art)
	}
	movies, err := h.app.mediux.collectionMovies(context.Background(), "77")
	if err != nil || len(movies) != 2 || !movies[0].Background || movies[1].Background || !movies[1].Poster {
		t.Fatalf("collection movies: %+v %v", movies, err)
	}
}

func TestTextlessArtHasNoLanguage(t *testing.T) {
	for code, want := range map[string]string{"xx": "", "": "", "en": "en", "pt-BR": "pt-br", "English": "en"} {
		if got := mediuxLanguage(code); got != want {
			t.Errorf("mediuxLanguage(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestOldMediuxKeyIsDroppedFromSettings(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/settings.json"
	if err := os.WriteFile(path, []byte(`{"api_token":"old-shared-key","cache_hours":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := loadSettings(dir)
	if err != nil {
		t.Fatalf("a settings file with the old key should still load: %v", err)
	}
	if err := store.save(store.get()); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "old-shared-key") || store.get().CacheHours != 5 {
		t.Errorf("the old key should be gone and the rest kept: %s", raw)
	}
}

func TestHalfReadIndexIsNotTreatedAsComplete(t *testing.T) {
	h := newHarness(t, nil)
	// The movie list loads, but its only chunk fails.
	slowDown.Store(0)
	mx := h.app.mediux
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/movies" {
			_, _ = w.Write([]byte(`{"data":[{"path":"/movies/chunks/0","updatedAt":"1","itemCount":3},{"path":"/movies/chunks/1","updatedAt":"1","itemCount":1}]}`))
			return
		}
		if r.URL.Path == "/movies/chunks/0" {
			_, _ = w.Write([]byte(`{"data":[{"id":291870,"title":"Dirty Grandpa","year":2016,"hasSets":true}]}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	mx.endpoint = broken.URL
	ctx := context.Background()
	if _, err := mx.artworkCounts(ctx, typeMovie, []string{"291870", "555"}); err == nil {
		t.Fatal("availability must not be answered from a half-read list")
	}
	// Searching still works with what was read.
	list, err := mx.searchMovies(ctx, "Dirty Grandpa")
	if err != nil || len(list) == 0 || list[0].ID != "291870" {
		t.Errorf("search from the part that was read: %v %v", list, err)
	}
}

func TestFailedIndexLoadWaitsBeforeTryingAgain(t *testing.T) {
	h := newHarness(t, nil)
	var asked atomic.Int32
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(down.Close)
	h.app.mediux.endpoint = down.URL
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := h.app.mediux.searchShows(ctx, "1923"); err == nil {
			t.Fatal("search should fail while Mediux is down")
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("Mediux was asked %d times; a failed load should wait a few minutes", n)
	}
}

func TestEmptyAnswerIsNotData(t *testing.T) {
	var list []indexEntry
	if err := decodeEnvelope("/movies/chunks/0", []byte(`{}`), &list, nil); err == nil {
		t.Error("an answer without data should be an error")
	}
	if err := decodeEnvelope("/movies/chunks/0", []byte(`{"data":[]}`), &list, nil); err != nil {
		t.Errorf("an empty list is a real answer: %v", err)
	}
}
