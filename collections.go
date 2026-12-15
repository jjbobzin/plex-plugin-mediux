package main

// Collections: your Plex movie collections that Mediux has art for. A
// collection set dresses the collection itself, its poster and background,
// which this plugin sends to Plex directly: Plex never asks a metadata
// provider for collection art. The same set can also give each movie in the
// collection its poster, saved as that movie's pick.
//
// Plex names the collections it makes after TMDB's ("The Matrix
// Collection"), and so does Mediux, so the two are matched by name.
// Collections Kometa builds by genre or list don't match and are left out.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- Plex's collections ------------------------------------------------------

// plexCollection is one collection in one Plex movie library.
type plexCollection struct {
	server  int    // index in the settings' server list
	Server  string `json:"server"`
	Library string `json:"library"`
	Machine string `json:"machine,omitempty"` // with Key, an "Open in Plex" link
	Key     string `json:"key"`               // the collection's ratingKey
	title   string
	thumb   string
	count   int
}

// movieCollections lists the collections in a server's movie libraries.
func (pc *plexClient) movieCollections(ctx context.Context, srv plexServer) ([]plexCollection, error) {
	sections, err := pc.sections(ctx, srv)
	if err != nil {
		return nil, err
	}
	machine := srv.Machine
	if machine == "" {
		if idx, err := pc.index(ctx, srv, 6*time.Hour); err == nil {
			machine = idx.machine
		}
	}
	var out []plexCollection
	for _, d := range sections {
		if d.Type != "movie" {
			continue
		}
		var raw struct {
			MediaContainer struct {
				Metadata []map[string]json.RawMessage `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if err := pc.do(ctx, srv, http.MethodGet, "/library/sections/"+url.PathEscape(d.Key)+"/collections", &raw); err != nil {
			return nil, err
		}
		for _, m := range raw.MediaContainer.Metadata {
			key, title := rawString(m["ratingKey"]), strings.TrimSpace(rawString(m["title"]))
			if !numericID(key) || title == "" {
				continue
			}
			n, _ := strconv.Atoi(rawString(m["childCount"]))
			out = append(out, plexCollection{Server: srv.Name, Library: d.Title, Machine: machine, Key: key,
				title: title, thumb: rawString(m["thumb"]), count: n})
		}
	}
	return out, nil
}

// setCollectionImage has Plex download an image and use it for a collection:
// kind "posters" for the poster, "arts" for the background.
func (pc *plexClient) setCollectionImage(ctx context.Context, srv plexServer, key, kind, imageURL string) error {
	if !numericID(key) || (kind != "posters" && kind != "arts") {
		return errors.New("not a collection")
	}
	return pc.do(ctx, srv, http.MethodPost, "/library/metadata/"+key+"/"+kind+"?url="+url.QueryEscape(imageURL), nil)
}

// collectionKey makes Plex's and Mediux's collection names comparable:
// "The Matrix Collection" and "Matrix" both become "matrix".
func collectionKey(title string) string {
	return strings.TrimSuffix(normTitle(title), "collection")
}

// ---- Mediux's collections -----------------------------------------------------

// collectionsByKey maps collection names to Mediux collections that have sets.
func (c *mediuxClient) collectionsByKey(ctx context.Context) (map[string]indexEntry, error) {
	if err := c.collections.ensure(ctx, c); err != nil {
		return nil, err
	}
	out := map[string]indexEntry{}
	for _, e := range c.collections.all() {
		k := collectionKey(e.Title)
		if !e.HasSets || k == "" || !numericID(string(e.ID)) {
			continue
		}
		// Two collections with one name: keep the older (lower) ID every time.
		if old, ok := out[k]; ok {
			a, _ := strconv.Atoi(string(old.ID))
			b, _ := strconv.Atoi(string(e.ID))
			if a <= b {
				continue
			}
		}
		out[k] = e
	}
	return out, nil
}

// collectionInfo is a Mediux collection: its name and its movies.
type collectionInfo struct {
	ID     flexID `json:"id"`
	Title  string `json:"title"`
	Year   int    `json:"year"`
	Movies []struct {
		ID    flexID `json:"id"`
		Title string `json:"title"`
		Year  int    `json:"year"`
	} `json:"movies"`
}

func (c *mediuxClient) collectionInfo(ctx context.Context, id string) (collectionInfo, error) {
	var out collectionInfo
	err := c.get(ctx, "/collections/"+id, "", &out, nil)
	return out, err
}

// ---- saved collection picks ----------------------------------------------------

// collectionPick is the set chosen for a collection, and what it was used for.
type collectionPick struct {
	SetID            string    `json:"set_id"`
	Creator          string    `json:"creator"`
	Title            string    `json:"title"`
	ColPoster        bool      `json:"col_poster"`
	ColBackground    bool      `json:"col_background"`
	MoviePosters     bool      `json:"movie_posters"`
	MovieBackgrounds bool      `json:"movie_backgrounds"`
	Updated          time.Time `json:"updated"`
}

type collectionPickStore struct {
	path  string
	mu    sync.Mutex
	picks map[string]collectionPick // by Mediux collection ID
}

func loadCollectionPicks(dir string) *collectionPickStore {
	s := &collectionPickStore{path: filepath.Join(dir, "collection-picks.json"), picks: map[string]collectionPick{}}
	if raw, err := os.ReadFile(s.path); err == nil {
		_ = json.Unmarshal(raw, &s.picks)
	}
	return s
}

func (s *collectionPickStore) get(id string) *collectionPick {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.picks[id]; ok {
		return &p
	}
	return nil
}

// put saves a pick; nil removes it. If the file can't be written, nothing
// changes, so trying again does the whole job.
func (s *collectionPickStore) put(id string, p *collectionPick) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]collectionPick, len(s.picks)+1)
	for k, v := range s.picks {
		next[k] = v
	}
	if p == nil {
		delete(next, id)
	} else {
		p.Updated = time.Now()
		next[id] = *p
	}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.picks = next
	return nil
}

// ---- the Collections page ------------------------------------------------------

type collectionItem struct {
	ID     string           `json:"mediux_id"`
	Title  string           `json:"title"`
	Year   int              `json:"year,omitempty"`
	Poster string           `json:"poster,omitempty"`
	Movies int              `json:"movies"`
	Places []plexCollection `json:"places"`
	Pick   *collectionPick  `json:"pick,omitempty"`
}

// colListCache keeps the matched list for a few minutes: building it asks
// every Plex server and reads Mediux's whole collection index.
type colListCache struct {
	mu    sync.Mutex
	at    time.Time
	items []collectionItem
	other int
}

// collectionList matches every Plex movie collection to Mediux.
func (ui *webUI) collectionList(ctx context.Context, refresh bool) ([]collectionItem, int, error) {
	cache := &ui.colList
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !refresh && cache.items != nil && time.Since(cache.at) < 5*time.Minute {
		return cache.items, cache.other, nil
	}
	byKey, err := ui.provider.mediux.collectionsByKey(ctx)
	if err != nil {
		return nil, 0, err
	}
	cfg := ui.settings.get()
	byID := map[string]*collectionItem{}
	other := map[string]bool{}
	var firstErr error
	for i, srv := range cfg.PlexServers {
		if srv.Token == "" {
			continue
		}
		cols, err := ui.plex.movieCollections(ctx, srv)
		if err != nil {
			log.Printf("Plex %s collections: %v", srv.Name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, pc := range cols {
			e, ok := byKey[collectionKey(pc.title)]
			if !ok {
				other[normTitle(pc.title)] = true
				continue
			}
			pc.server = i
			id := string(e.ID)
			it := byID[id]
			if it == nil {
				it = &collectionItem{ID: id, Title: e.Title, Year: e.Year, Places: []plexCollection{}}
				byID[id] = it
			}
			if thumb, _, _ := strings.Cut(pc.thumb, "?"); it.Poster == "" && thumb != "" {
				it.Poster = plexImageURL(i, thumb, 200, 300)
			}
			if pc.count > it.Movies {
				it.Movies = pc.count
			}
			it.Places = append(it.Places, pc)
		}
	}
	if len(byID) == 0 && firstErr != nil {
		return nil, 0, firstErr
	}
	items := make([]collectionItem, 0, len(byID))
	for _, it := range byID {
		items = append(items, *it)
	}
	sort.Slice(items, func(i, j int) bool { return normTitle(items[i].Title) < normTitle(items[j].Title) })
	cache.items, cache.other, cache.at = items, len(other), time.Now()
	return items, len(other), nil
}

// collections answers GET /api/collections (?refresh=1 rereads Plex).
func (ui *webUI) collections(w http.ResponseWriter, r *http.Request) {
	cfg := ui.settings.get()
	if !hasPlexToken(cfg.PlexServers) {
		writeJSON(w, 200, map[string]any{"configured": false, "items": []any{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	items, other, err := ui.collectionList(ctx, r.URL.Query().Get("refresh") == "1")
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	out := make([]collectionItem, len(items))
	for i, it := range items {
		it.Pick = ui.colPicks.get(it.ID)
		out[i] = it
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"configured": true, "items": out, "other": other})
}

// colSetMovie is one movie a collection set has art for.
type colSetMovie struct {
	collectionMovie
	InPlex bool `json:"in_plex"`
}

type colSetCard struct {
	ID         string        `json:"id"`
	Name       string        `json:"name,omitempty"`
	Creator    string        `json:"creator"`
	Updated    time.Time     `json:"updated,omitzero"`
	Popularity float64       `json:"popularity"`
	Favorite   int           `json:"favorite,omitempty"`
	Poster     string        `json:"poster,omitempty"`
	Background string        `json:"background,omitempty"`
	Movies     []colSetMovie `json:"movies"`
	// MyMovies and AuraMovies count the collection's movies that use this
	// set today, through your picks or through AURA.
	MyMovies   int `json:"my_movies,omitempty"`
	AuraMovies int `json:"aura_movies,omitempty"`
}

// moviesUsing counts the collection's movies whose poster or background
// comes from this set: by your pick, or by AURA's (AURA records the image).
func (ui *webUI) moviesUsing(s apiSet) (mine, aura int) {
	if s.Collection == nil {
		return 0, 0
	}
	id := string(s.ID)
	for _, m := range s.Collection.Movies {
		tmdb := string(m.ID)
		if !numericID(tmdb) {
			continue
		}
		if p := ui.provider.picks.get(typeMovie, tmdb); p != nil && (p.PosterSet == id || p.BackSet == id) {
			mine++
			continue
		}
		if pin := ui.provider.auraFor(typeMovie, tmdb); pin != nil &&
			(m.Poster != nil && pin.Poster == m.Poster.ID || m.Backdrop != nil && pin.Backdrop == m.Backdrop.ID) {
			aura++
		}
	}
	return mine, aura
}

// plexHave lists every title on your Plex servers, by "movie:603".
func (ui *webUI) plexHave(ctx context.Context) map[string]bool {
	have := map[string]bool{}
	for _, srv := range ui.settings.get().PlexServers {
		if srv.Token == "" {
			continue
		}
		idx, err := ui.plex.index(ctx, srv, 6*time.Hour)
		if err != nil {
			continue
		}
		for key := range idx.items {
			have[key] = true
		}
	}
	return have
}

// collectionArt picks the collection's own poster and background from a set.
func collectionArt(s apiSet, title string) (poster, background *artwork) {
	if s.Collection == nil {
		return nil, nil
	}
	cs := setOf(s, s.Collection, title)
	for i := range cs.Art {
		a := &cs.Art[i]
		switch a.Kind {
		case kindPoster:
			if poster == nil || a.Language == "en" {
				poster = a
			}
		case kindBackdrop:
			if background == nil || a.Language == "" {
				background = a
			}
		}
	}
	return poster, background
}

// moviesOf lists the movies a collection set has posters or backgrounds for.
func moviesOf(s apiSet, have map[string]bool) []colSetMovie {
	out := []colSetMovie{}
	if s.Collection == nil {
		return out
	}
	for _, m := range s.Collection.Movies {
		if !numericID(string(m.ID)) {
			continue
		}
		cm := colSetMovie{collectionMovie: collectionMovie{TMDB: string(m.ID), Title: m.Title, Year: m.Year}, InPlex: have["movie:"+string(m.ID)]}
		for _, a := range setOf(apiSet{ID: s.ID}, &m, "").Art {
			switch a.Kind {
			case kindPoster:
				cm.Poster, cm.PosterURL = true, thumbURL(a)
			case kindBackdrop:
				cm.Background, cm.BackgroundURL = true, thumbURL(a)
			}
		}
		if cm.Poster || cm.Background {
			out = append(out, cm)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Year != out[j].Year {
			return out[i].Year < out[j].Year
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// collectionSets answers GET /api/collection-sets?id=2344: one collection's
// sets on Mediux and where the collection is in your Plex.
func (ui *webUI) collectionSets(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if !numericID(id) {
		writeJSON(w, 400, map[string]string{"error": "unknown collection"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	mx := ui.provider.mediux
	info, err := mx.collectionInfo(ctx, id)
	if errors.Is(err, errNotFound) {
		writeJSON(w, 404, map[string]string{"error": "Mediux doesn't have that collection."})
		return
	}
	if err != nil {
		status, msg := mediuxProblem(err)
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}
	sets, err := mx.titleSets(ctx, "collections", "collection-set", id)
	if err != nil {
		status, msg := mediuxProblem(err)
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}
	have := ui.plexHave(ctx)
	cfg := ui.settings.get()
	priority, excluded := rankMap(cfg.PriorityCreators), rankMap(cfg.ExcludedCreators)
	cards := []colSetCard{}
	for _, s := range sets {
		if _, skip := excluded[strings.ToLower(s.Creator.Username)]; skip {
			continue
		}
		poster, background := collectionArt(s, info.Title)
		card := colSetCard{ID: string(s.ID), Name: strings.TrimSpace(s.Title), Creator: s.Creator.Username,
			Popularity: float64(s.DownloadCount), Movies: moviesOf(s, have)}
		card.Updated, _ = time.Parse(time.RFC3339Nano, s.UpdatedAt)
		card.MyMovies, card.AuraMovies = ui.moviesUsing(s)
		if r, ok := priority[strings.ToLower(card.Creator)]; ok {
			card.Favorite = r + 1
		}
		if poster != nil {
			card.Poster = thumbURL(*poster)
		}
		if background != nil {
			card.Background = thumbURL(*background)
		}
		if card.Poster == "" && card.Background == "" && len(card.Movies) == 0 {
			continue
		}
		cards = append(cards, card)
	}
	sort.SliceStable(cards, func(i, j int) bool {
		fi, fj := cards[i].Favorite, cards[j].Favorite
		if (fi > 0) != (fj > 0) {
			return fi > 0
		}
		if fi != fj {
			return fi < fj
		}
		return cards[i].Popularity > cards[j].Popularity
	})
	inPlex := 0
	for _, m := range info.Movies {
		if have["movie:"+string(m.ID)] {
			inPlex++
		}
	}
	out := map[string]any{"id": id, "title": info.Title, "year": info.Year, "sets": cards,
		"movies_in_plex": inPlex, "places": []plexCollection{}, "pick": ui.colPicks.get(id)}
	if items, _, err := ui.collectionList(ctx, false); err == nil {
		for _, it := range items {
			if it.ID == id {
				out["places"], out["poster"] = it.Places, it.Poster
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, out)
}

// saveCollectionArt answers POST /api/collection-art: use a set for a
// collection's own art, its movies' posters and backgrounds, or both.
func (ui *webUI) saveCollectionArt(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Collection       string `json:"collection"`
		SetID            string `json:"set_id"`
		ColPoster        bool   `json:"col_poster"`
		ColBackground    bool   `json:"col_background"`
		MoviePosters     bool   `json:"movie_posters"`
		MovieBackgrounds bool   `json:"movie_backgrounds"`
		Clear            bool   `json:"clear"`
		NoRefresh        bool   `json:"no_refresh"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil || !numericID(in.Collection) || !numericID(in.SetID) {
		writeJSON(w, 400, map[string]string{"error": "choose a collection and one of its sets"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	cfg := ui.settings.get()

	if in.Clear {
		old := ui.colPicks.get(in.Collection)
		if err := ui.colPicks.put(in.Collection, nil); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		cleared := 0
		if old != nil {
			for _, p := range ui.provider.picks.list() {
				if p.Type != typeMovie || (p.PosterSet != old.SetID && p.BackSet != old.SetID) {
					continue
				}
				if p.PosterSet == old.SetID {
					p.PosterSet = ""
				}
				if p.BackSet == old.SetID {
					p.BackSet = ""
				}
				if ui.provider.picks.put(p) == nil {
					cleared++
				}
			}
		}
		status := "Stopped using it. Plex keeps the collection art it has until you use another set."
		if cleared > 0 {
			status += " " + plural(cleared, "movie", "movies") + " go back to your other picks and rules at their next refresh."
		}
		writeJSON(w, 200, map[string]any{"status": status, "pick": nil})
		return
	}
	if !(in.ColPoster || in.ColBackground || in.MoviePosters || in.MovieBackgrounds) {
		writeJSON(w, 400, map[string]string{"error": "choose at least one part of the set"})
		return
	}
	var s apiSet
	if err := ui.provider.mediux.get(ctx, "/collection-set/"+in.SetID, "", &s, nil); err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	if s.Collection == nil || string(s.Collection.ID) != "" && string(s.Collection.ID) != in.Collection {
		writeJSON(w, 400, map[string]string{"error": "that set isn't for this collection; open the collection again"})
		return
	}
	title := s.Collection.Title
	var notes []string
	problem := false

	// Movies: each gets the set as its own pick.
	var picked []userPick
	if in.MoviePosters || in.MovieBackgrounds {
		var kept int
		var err error
		picked, kept, err = ui.pickCollectionMovies(ctx, in.SetID, in.MoviePosters, in.MovieBackgrounds)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		if len(picked) > 0 {
			notes = append(notes, "Saved as the pick for "+plural(len(picked), "movie", "movies")+".")
		}
		if kept > 0 {
			notes = append(notes, plural(kept, "movie keeps", "movies keep")+" Plex's art, as you chose.")
		}
	}

	// The collection itself: Plex downloads the image straight from Mediux.
	poster, background := collectionArt(s, title)
	if (in.ColPoster && poster != nil || in.ColBackground && background != nil) && !in.NoRefresh {
		items, _, err := ui.collectionList(ctx, false)
		var places []plexCollection
		for _, it := range items {
			if it.ID == in.Collection {
				places = it.Places
			}
		}
		switch {
		case err != nil:
			notes, problem = append(notes, "Couldn't read your Plex collections: "+err.Error()), true
		case len(places) == 0:
			notes = append(notes, "This collection isn't in your Plex libraries, so only the pick was saved.")
		}
		var done, failed []string
		for _, pl := range places {
			if pl.server >= len(cfg.PlexServers) || cfg.PlexServers[pl.server].Name != pl.Server {
				continue // the server list changed since the collections were read
			}
			srv := cfg.PlexServers[pl.server]
			var errs []string
			if in.ColPoster && poster != nil {
				if err := ui.plex.setCollectionImage(ctx, srv, pl.Key, "posters", imageURL(*poster, cfg.Quality)); err != nil {
					errs = append(errs, err.Error())
				}
			}
			if in.ColBackground && background != nil {
				if err := ui.plex.setCollectionImage(ctx, srv, pl.Key, "arts", imageURL(*background, cfg.Quality)); err != nil {
					errs = append(errs, err.Error())
				}
			}
			if len(errs) > 0 {
				failed = append(failed, strings.Join(errs, "; "))
			} else {
				done = append(done, pl.Library+" on "+pl.Server)
			}
		}
		var parts []string
		if in.ColPoster && poster != nil {
			parts = append(parts, "poster")
		}
		if in.ColBackground && background != nil {
			parts = append(parts, "background")
		}
		what := strings.Join(parts, " and ")
		if len(done) > 0 {
			notes = append([]string{"Plex has the new " + what + " for " + title + " in " + strings.Join(unique(done), ", ") + "."}, notes...)
		}
		if len(failed) > 0 {
			notes, problem = append(notes, "Plex refused it: "+strings.Join(failed, "; ")), true
		}
	} else if in.NoRefresh && (in.ColPoster || in.ColBackground) {
		notes = append([]string{"Pick saved; the collection art goes to Plex the next time you use this set with Send to Plex now on."}, notes...)
	}

	pick := &collectionPick{SetID: in.SetID, Creator: s.Creator.Username, Title: title,
		ColPoster: in.ColPoster && poster != nil, ColBackground: in.ColBackground && background != nil,
		MoviePosters: in.MoviePosters, MovieBackgrounds: in.MovieBackgrounds}
	if err := ui.colPicks.put(in.Collection, pick); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	result := "picked"
	if problem {
		result = "error"
	}
	ui.activity.add("collection", title, result, strings.Join(notes, " "))
	if len(picked) > 0 && !in.NoRefresh && cfg.RefreshPlex && hasPlexToken(cfg.PlexServers) {
		ui.refreshMovies(cfg, picked, "Collection pick saved")
		notes = append(notes, "Refreshing those movies in Plex now; Activity shows each one.")
	}
	if len(notes) == 0 {
		notes = append(notes, "Saved.")
	}
	writeJSON(w, 200, map[string]any{"status": strings.Join(notes, " "), "pick": ui.colPicks.get(in.Collection), "problem": problem})
}

// pickCollectionMovies saves a collection set as the pick for each of its
// movies, for the poster, the background or both. Movies you set to keep
// Plex's art are left alone; kept counts them.
func (ui *webUI) pickCollectionMovies(ctx context.Context, setID string, poster, background bool) (picked []userPick, kept int, err error) {
	movies, err := ui.provider.mediux.collectionMovies(ctx, setID)
	if err != nil {
		return nil, 0, err
	}
	for _, m := range movies {
		p := userPick{Type: typeMovie, TMDB: m.TMDB, Title: m.Title, Year: m.Year}
		if old := ui.provider.picks.get(typeMovie, m.TMDB); old != nil {
			p = *old
		}
		changed := false
		if poster && m.Poster {
			p.PosterSet, changed = setID, true
		}
		if background && m.Background {
			p.BackSet, changed = setID, true
		}
		if !changed {
			continue
		}
		if p.KeepPlex {
			kept++
			continue
		}
		if err := ui.provider.picks.put(p); err != nil {
			return picked, kept, err
		}
		picked = append(picked, p)
	}
	return picked, kept, nil
}

// refreshMovies asks Plex to refresh movies one by one in the background,
// noting each in Activity.
func (ui *webUI) refreshMovies(cfg settings, picked []userPick, what string) {
	go func() {
		for _, p := range picked {
			bg, done := context.WithTimeout(context.Background(), 3*time.Minute)
			res, err := ui.plex.refresh(bg, cfg.PlexServers, typeMovie, p.TMDB, cfg.ReplaceLocked)
			done()
			detail, result := what+"; "+res.describe(), "picked"
			if err != nil {
				detail, result = detail+"; Plex refresh problem: "+err.Error(), "error"
			} else if len(res.Asked) == 0 && len(res.Skipped) == 0 {
				detail = what + "; not in your Plex libraries yet (it will be used when it's added)"
			}
			ui.activity.add("movie", p.Title, result, detail)
		}
	}()
}
