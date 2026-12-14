package main

// Mediux API client, for the public REST API at api.mediux.io. It replaced
// Mediux's GraphQL API in Dec 2026 (AURA 1.0 moved to it the same day) and
// needs no key. The first version of this client, its collection handling and
// its error clean-up were adapted from Pukabyte's silo-plugin-mediux
// (https://github.com/Pukabyte/silo-plugin-mediux, AGPL-3.0-or-later).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// mediuxAPI is Mediux's public API. Tests point mediuxClient.endpoint at a fake.
const mediuxAPI = "https://api.mediux.io"

// imageHost serves Mediux images. Tests point it at a fake.
var imageHost = "https://img.mediux.io"

// errNotFound means Mediux doesn't have the title, set or image.
var errNotFound = errors.New("not on Mediux")

// errPaused means Mediux asked us to wait while a request waited for a slot.
var errPaused = errors.New("Mediux asked us to wait")

var assetID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

// imageExt is a file extension Mediux uses for an original image.
var imageExt = regexp.MustCompile(`^[a-z0-9]{2,5}$`)

// Artwork kinds.
const (
	kindPoster   = "poster"
	kindBackdrop = "backdrop"
	kindLogo     = "logo"
	kindSeason   = "season"
	kindStill    = "still" // episode title card
)

type artwork struct {
	ID, Creator, Kind, SetID string
	Ext                      string // the original file's extension, like jpg or png
	Season, Episode          int
	Popularity               float64
	Modified                 time.Time
	Rank                     int
	Language                 string
}

type set struct {
	ID, Creator string
	Title       string    // the set's name on Mediux
	Updated     time.Time // when the creator last changed it
	Popularity  float64   // downloads, which Mediux (and AURA) now rank sets by
	Art         []artwork
	Collection  string // collection name, for collection sets
}

type bundle struct{ Sets []set }

type mediaType string

const (
	typeMovie mediaType = "movie"
	typeShow  mediaType = "show"
)

type cacheEntry struct {
	b     bundle
	until time.Time
}

type flight struct {
	done chan struct{}
	b    bundle
	err  error
}

// keptResponse is a Mediux answer kept with its ETag, so Mediux can reply
// "not modified" instead of sending it again.
type keptResponse struct {
	etag  string
	body  []byte
	stamp string    // the version the caller knows it by, like a set's updatedAt
	at    time.Time // when Mediux last sent or confirmed it
	used  time.Time
}

const (
	maxKeptBytes   = 32 << 20
	stampTrust     = 24 * time.Hour   // a copy whose stamp still matches is used without asking, for this long
	longestWait    = time.Minute      // longer pauses fail requests until they're over
	floodPause     = 10 * time.Minute // a 429 that doesn't say how long
	busyPause      = 30 * time.Second // a 503 that doesn't say how long
	maxResponse    = 8 << 20
	titleCacheTime = 12 * time.Hour
)

type mediuxClient struct {
	settings *settingsStore
	endpoint string
	http     *http.Client
	sem      chan struct{} // requests for Plex
	pageSem  chan struct{} // the settings page's own, so a busy Plex can't crowd it out
	bgSem    chan struct{} // index loads, so they never hold up Plex

	mu         sync.Mutex
	cache      map[string]cacheEntry
	flights    map[string]*flight
	generation uint64

	keptMu    sync.Mutex
	kept      map[string]*keptResponse
	keptBytes int

	pauseMu sync.Mutex
	paused  time.Time

	healthMu sync.Mutex
	lastOK   time.Time
	lastErr  string
	errAt    time.Time

	titleMu sync.Mutex
	titles  map[string]titleEntry

	extMu sync.Mutex
	exts  map[string]string

	collectionMu    sync.Mutex
	collectionCache map[string]collectionEntry

	shows, movies *chunkedIndex[indexEntry]
	collections   *chunkedIndex[indexEntry] // movie collections, for the Collections page
	creatorDir    *chunkedIndex[creatorEntry]

	availMu  sync.Mutex
	avail    map[mediaType]map[string]bool
	availGen map[mediaType]int
}

func newMediuxClient(store *settingsStore) *mediuxClient {
	c := &mediuxClient{
		settings: store,
		endpoint: mediuxAPI,
		http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // lookups answer with a redirect we read ourselves
		}},
		sem:             make(chan struct{}, 4),
		pageSem:         make(chan struct{}, 3),
		bgSem:           make(chan struct{}, 3),
		cache:           map[string]cacheEntry{},
		flights:         map[string]*flight{},
		kept:            map[string]*keptResponse{},
		titles:          map[string]titleEntry{},
		exts:            map[string]string{},
		collectionCache: map[string]collectionEntry{},
		avail:           map[mediaType]map[string]bool{},
		availGen:        map[mediaType]int{},
		shows:           &chunkedIndex[indexEntry]{path: "/shows", every: 6 * time.Hour},
		movies:          &chunkedIndex[indexEntry]{path: "/movies", every: 6 * time.Hour},
		collections:     &chunkedIndex[indexEntry]{path: "/collections", every: 6 * time.Hour},
		creatorDir:      &chunkedIndex[creatorEntry]{path: "/users", every: 24 * time.Hour},
	}
	store.onChange(c.invalidate)
	return c
}

// invalidate drops cached artwork so new settings apply on the next refresh.
func (c *mediuxClient) invalidate() {
	c.mu.Lock()
	c.cache = map[string]cacheEntry{}
	c.generation++
	c.mu.Unlock()
}

// preload reads the title indexes in the background when the container
// starts, so title searches and the Library's Mediux check are quick.
func (c *mediuxClient) preload(ctx context.Context) {
	for _, ix := range []*chunkedIndex[indexEntry]{c.shows, c.movies} {
		if err := ix.ensure(ctx, c); err != nil {
			log.Printf("Mediux %s index: %v", ix.path, err)
		}
	}
}

// ---- requests -------------------------------------------------------------

type backgroundKey struct{}

// inBackground marks requests that may wait behind Plex's.
func inBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

type plexKey struct{}

// forPlex marks requests made to answer Plex. Everything not marked either
// way comes from the settings page.
func forPlex(ctx context.Context) context.Context {
	return context.WithValue(ctx, plexKey{}, true)
}

// do sends one GET to the Mediux API.
func (c *mediuxClient) do(ctx context.Context, path, etag string) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+path, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	// Mediux sits behind Cloudflare, which blocks requests without a clear client name.
	req.Header.Set("User-Agent", "plex-plugin-mediux/"+version)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	sem := c.pageSem
	switch {
	case ctx.Value(backgroundKey{}) != nil:
		sem = c.bgSem
	case ctx.Value(plexKey{}) != nil:
		sem = c.sem
	}
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	defer func() { <-sem }()
	// A pause may have started while this request waited for its slot.
	if !c.pausedUntil().IsZero() {
		return nil, nil, errPaused
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.noteError(fmt.Sprintf("Mediux request failed: %v", err))
		return nil, nil, fmt.Errorf("Mediux request failed (%s): %w", path, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxResponse {
		return nil, nil, errors.New("Mediux response exceeds size limit")
	}
	return res, body, nil
}

// fetch gets a path's body, reusing a kept copy when Mediux says it hasn't
// changed. With a stamp, a kept copy of the same stamp is used without asking
// for up to a day. keep=false is for large answers read once (index chunks).
func (c *mediuxClient) fetch(ctx context.Context, path, stamp string, keep bool) ([]byte, error) {
	var etag string
	kept, isKept := c.keptFor(path)
	if isKept {
		if stamp != "" && kept.stamp == stamp && time.Since(kept.at) < stampTrust {
			return kept.body, nil
		}
		etag = kept.etag
	}
	for attempt := 0; ; attempt++ {
		if err := c.waitForPause(ctx); err != nil {
			return nil, err
		}
		res, body, err := c.do(ctx, path, etag)
		if errors.Is(err, errPaused) {
			continue // waitForPause decides whether to wait or give up
		}
		if err != nil {
			return nil, err
		}
		switch s := res.StatusCode; {
		case s == http.StatusNotModified && isKept:
			c.confirmKept(path, kept.etag, stamp)
			c.noteOK()
			return kept.body, nil
		case s >= 200 && s < 300:
			if tag := res.Header.Get("ETag"); tag != "" && keep {
				c.keep(path, tag, body, stamp)
			} else {
				c.dropKept(path) // never answer from an older copy than this one
			}
			c.noteOK()
			return body, nil
		case s == http.StatusNotFound || s == http.StatusGone:
			c.dropKept(path)
			c.noteOK()
			return nil, errNotFound
		case s == http.StatusTooManyRequests || s == http.StatusServiceUnavailable:
			until := c.slowDown(res)
			if attempt == 0 && time.Until(until) <= longestWait {
				continue
			}
			return nil, slowDownError(until)
		default:
			err := apiError(path, s, body)
			c.noteError(err.Error())
			log.Printf("%v", err)
			return nil, err
		}
	}
}

// get reads a path's data (and meta, when given) from Mediux's response envelope.
func (c *mediuxClient) get(ctx context.Context, path, stamp string, data, meta any) error {
	body, err := c.fetch(ctx, path, stamp, true)
	if err != nil {
		return err
	}
	return decodeEnvelope(path, body, data, meta)
}

func decodeEnvelope(path string, body []byte, data, meta any) error {
	var env struct {
		Data json.RawMessage `json:"data"`
		Meta json.RawMessage `json:"meta"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("couldn't read Mediux's answer for %s: %w", path, err)
	}
	if data != nil {
		if len(env.Data) == 0 {
			return fmt.Errorf("Mediux's answer for %s had no data", path)
		}
		if err := json.Unmarshal(env.Data, data); err != nil {
			return fmt.Errorf("couldn't read Mediux's answer for %s: %w", path, err)
		}
	}
	if meta != nil && len(env.Meta) > 0 {
		if err := json.Unmarshal(env.Meta, meta); err != nil {
			return fmt.Errorf("couldn't read Mediux's answer for %s: %w", path, err)
		}
	}
	return nil
}

// apiError describes a failed request with Mediux's own message.
func apiError(path string, status int, body []byte) error {
	var env struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	msg := fmt.Sprintf("Mediux API status %d (%s)", status, path)
	if env.Error != nil {
		if detail := cleanText(env.Error.Message); detail != "" {
			msg += ": " + detail
		}
		if code := cleanText(env.Error.Code); code != "" {
			msg += " [" + code + "]"
		}
	}
	return errors.New(msg)
}

// cleanText keeps an upstream message readable and short.
func cleanText(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	if runes := []rune(value); len(runes) > 300 {
		value = string(runes[:300]) + "…"
	}
	return value
}

// lookup follows one of Mediux's ID lookups (like /shows/tvdb/81189), which
// answer with a redirect to the title. It returns the title's TMDB ID, or ""
// when Mediux doesn't have it.
func (c *mediuxClient) lookup(ctx context.Context, path string) (string, error) {
	for attempt := 0; ; attempt++ {
		if err := c.waitForPause(ctx); err != nil {
			return "", err
		}
		res, body, err := c.do(ctx, path, "")
		if errors.Is(err, errPaused) {
			continue
		}
		if err != nil {
			return "", err
		}
		switch s := res.StatusCode; {
		case s >= 300 && s < 400:
			c.noteOK()
			loc, err := url.Parse(res.Header.Get("Location"))
			if err != nil {
				return "", fmt.Errorf("Mediux lookup %s: unreadable redirect", path)
			}
			id := loc.Path[strings.LastIndexByte(loc.Path, '/')+1:]
			if !numericID(id) {
				return "", fmt.Errorf("Mediux lookup %s: unexpected redirect", path)
			}
			return id, nil
		case s >= 200 && s < 300: // answered with the title itself
			c.noteOK()
			var t struct {
				ID flexID `json:"id"`
			}
			if err := decodeEnvelope(path, body, &t, nil); err != nil {
				return "", err
			}
			if !numericID(string(t.ID)) {
				return "", nil
			}
			return string(t.ID), nil
		case s == http.StatusNotFound || s == http.StatusGone:
			c.noteOK()
			return "", nil
		case s == http.StatusTooManyRequests || s == http.StatusServiceUnavailable:
			until := c.slowDown(res)
			if attempt == 0 && time.Until(until) <= longestWait {
				continue
			}
			return "", slowDownError(until)
		default:
			err := apiError(path, s, body)
			c.noteError(err.Error())
			return "", err
		}
	}
}

// ---- kept responses -------------------------------------------------------

func (c *mediuxClient) keptFor(path string) (keptResponse, bool) {
	c.keptMu.Lock()
	defer c.keptMu.Unlock()
	k := c.kept[path]
	if k == nil {
		return keptResponse{}, false
	}
	k.used = time.Now()
	return *k, true
}

func (c *mediuxClient) keep(path, etag string, body []byte, stamp string) {
	c.keptMu.Lock()
	defer c.keptMu.Unlock()
	if old := c.kept[path]; old != nil {
		c.keptBytes -= len(old.body)
	}
	now := time.Now()
	c.kept[path] = &keptResponse{etag: etag, body: body, stamp: stamp, at: now, used: now}
	c.keptBytes += len(body)
	for c.keptBytes > maxKeptBytes && len(c.kept) > 1 {
		var oldest string
		var when time.Time
		for p, k := range c.kept {
			if p != path && (oldest == "" || k.used.Before(when)) {
				oldest, when = p, k.used
			}
		}
		c.keptBytes -= len(c.kept[oldest].body)
		delete(c.kept, oldest)
	}
}

// confirmKept marks a kept copy as current after Mediux answered "not
// modified", unless a newer copy replaced it in the meantime.
func (c *mediuxClient) confirmKept(path, etag, stamp string) {
	c.keptMu.Lock()
	defer c.keptMu.Unlock()
	if k := c.kept[path]; k != nil && k.etag == etag {
		k.at, k.used = time.Now(), time.Now()
		if stamp != "" {
			k.stamp = stamp
		}
	}
}

func (c *mediuxClient) dropKept(path string) {
	c.keptMu.Lock()
	defer c.keptMu.Unlock()
	if old := c.kept[path]; old != nil {
		c.keptBytes -= len(old.body)
		delete(c.kept, path)
	}
}

// ---- slowing down ---------------------------------------------------------

// retryAfter is how long Mediux asked us to wait, in seconds or until a date.
func retryAfter(res *http.Response) (time.Duration, bool) {
	value := strings.TrimSpace(res.Header.Get("Retry-After"))
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return max(time.Duration(seconds)*time.Second, time.Second), true
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(time.Until(date), time.Second), true
	}
	return 0, false
}

// slowDown pauses every Mediux request for as long as a 429 or 503 asks.
func (c *mediuxClient) slowDown(res *http.Response) time.Time {
	wait, found := retryAfter(res)
	if !found {
		wait = floodPause
		if res.StatusCode == http.StatusServiceUnavailable {
			wait = busyPause
		}
	}
	until := time.Now().Add(wait)
	c.pauseMu.Lock()
	defer c.pauseMu.Unlock()
	if until.After(c.paused) {
		c.paused = until
		log.Printf("Mediux asked us to slow down (status %d); pausing requests until %s", res.StatusCode, until.Format(time.Kitchen))
	}
	return c.paused
}

// waitForPause waits out a short pause; during a long one requests fail.
func (c *mediuxClient) waitForPause(ctx context.Context) error {
	for {
		c.pauseMu.Lock()
		until := c.paused
		c.pauseMu.Unlock()
		wait := time.Until(until)
		if wait <= 0 {
			return nil
		}
		if wait > longestWait {
			return slowDownError(until)
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func slowDownError(until time.Time) error {
	return fmt.Errorf("Mediux asked us to slow down; trying again after %s", until.Format(time.Kitchen))
}

// pausedUntil is when requests start again after Mediux asked us to wait, zero when they aren't paused.
func (c *mediuxClient) pausedUntil() time.Time {
	c.pauseMu.Lock()
	defer c.pauseMu.Unlock()
	if time.Now().After(c.paused) {
		return time.Time{}
	}
	return c.paused
}

// ---- health, for the Dashboard ---------------------------------------------

func (c *mediuxClient) noteOK() {
	c.healthMu.Lock()
	c.lastOK = time.Now()
	c.healthMu.Unlock()
}

func (c *mediuxClient) noteError(msg string) {
	c.healthMu.Lock()
	c.lastErr, c.errAt = msg, time.Now()
	c.healthMu.Unlock()
}

type mediuxHealth struct {
	LastOK      time.Time `json:"last_ok,omitzero"`
	LastError   string    `json:"last_error,omitempty"`
	ErrorAt     time.Time `json:"error_at,omitzero"`
	PausedUntil time.Time `json:"paused_until,omitzero"`
}

func (c *mediuxClient) health() mediuxHealth {
	c.healthMu.Lock()
	h := mediuxHealth{LastOK: c.lastOK, LastError: c.lastErr, ErrorAt: c.errAt}
	c.healthMu.Unlock()
	if !h.ErrorAt.After(h.LastOK) { // fixed since
		h.LastError, h.ErrorAt = "", time.Time{}
	}
	h.PausedUntil = c.pausedUntil()
	return h
}

// checkConnection asks Mediux for its configuration, the smallest real request.
func (c *mediuxClient) checkConnection(ctx context.Context) error {
	var cfg struct {
		Languages []json.RawMessage `json:"languages"`
	}
	if err := c.get(ctx, "/config", "", &cfg, nil); err != nil {
		return err
	}
	if cfg.Languages == nil {
		return errors.New("Mediux answered, but not with its configuration")
	}
	return nil
}

// ---- Mediux's answers -------------------------------------------------------

// flexID reads an ID Mediux sends as a number (or, to be safe, a string).
type flexID string

func (f *flexID) UnmarshalJSON(raw []byte) error {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		*f = flexID(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}
	*f = flexID(n.String())
	return nil
}

type apiCreator struct {
	Username string `json:"username"`
}

type apiImage struct {
	ID        string `json:"id"`
	Extension string `json:"extension"`
	Language  string `json:"language"`
	UpdatedAt string `json:"updatedAt"`
}

type apiSetSummary struct {
	ID            flexID     `json:"id"`
	Creator       apiCreator `json:"creator"`
	DownloadCount int        `json:"downloadCount"`
	UpdatedAt     string     `json:"updatedAt"`
}

// apiEntity is a show, movie or collection inside a set, with the set's images for it.
type apiEntity struct {
	ID       flexID      `json:"id"`
	Title    string      `json:"title"`
	Year     int         `json:"year"`
	Poster   *apiImage   `json:"poster"`
	Backdrop *apiImage   `json:"backdrop"`
	Logo     *apiImage   `json:"logo"`
	Seasons  []apiSeason `json:"seasons"`
	Movies   []apiEntity `json:"movies"`
}

type apiSeason struct {
	SeasonNumber int       `json:"seasonNumber"`
	Poster       *apiImage `json:"poster"`
	Episodes     []struct {
		EpisodeNumber int       `json:"episodeNumber"`
		Titlecard     *apiImage `json:"titlecard"`
	} `json:"episodes"`
}

type apiSet struct {
	ID            flexID     `json:"id"`
	Title         string     `json:"title"`
	Creator       apiCreator `json:"creator"`
	DownloadCount int        `json:"downloadCount"`
	UpdatedAt     string     `json:"updatedAt"`
	Show          *apiEntity `json:"show"`
	Movie         *apiEntity `json:"movie"`
	Collection    *apiEntity `json:"collection"`
}

// ---- artwork -----------------------------------------------------------------

// artwork returns every Mediux set for a movie or show, cached per settings generation.
func (c *mediuxClient) artwork(ctx context.Context, typ mediaType, tmdbID string) (bundle, error) {
	cfg := c.settings.get()
	c.mu.Lock()
	key := fmt.Sprintf("%d:%s:%s", c.generation, typ, tmdbID)
	if e, ok := c.cache[key]; ok && time.Now().Before(e.until) {
		c.mu.Unlock()
		return e.b, nil
	}
	if f := c.flights[key]; f != nil {
		c.mu.Unlock()
		select {
		case <-f.done:
			return f.b, f.err
		case <-ctx.Done():
			return bundle{}, ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	gen := c.generation
	c.flights[key] = f
	c.mu.Unlock()

	b, err := c.fetchArtwork(ctx, typ, tmdbID)

	c.mu.Lock()
	if err == nil && gen == c.generation && cfg.CacheHours > 0 {
		if len(c.cache) >= 512 {
			c.evictOldestLocked()
		}
		ttl := time.Duration(cfg.CacheHours) * time.Hour
		if len(b.Sets) == 0 && ttl > 15*time.Minute {
			ttl = 15 * time.Minute // look again soon when nothing exists yet
		}
		c.cache[key] = cacheEntry{b, time.Now().Add(ttl)}
	}
	delete(c.flights, key)
	f.b, f.err = b, err
	close(f.done)
	c.mu.Unlock()
	return b, err
}

// forget drops one title's cached artwork so the next lookup asks Mediux again.
func (c *mediuxClient) forget(typ mediaType, tmdbID string) {
	c.mu.Lock()
	delete(c.cache, fmt.Sprintf("%d:%s:%s", c.generation, typ, tmdbID))
	c.mu.Unlock()
}

func (c *mediuxClient) evictOldestLocked() {
	var oldest string
	var until time.Time
	for k, v := range c.cache {
		if oldest == "" || v.until.Before(until) {
			oldest, until = k, v.until
		}
	}
	delete(c.cache, oldest)
}

func (c *mediuxClient) fetchArtwork(ctx context.Context, typ mediaType, tmdbID string) (bundle, error) {
	if !numericID(tmdbID) {
		return bundle{}, nil
	}
	family, setFamily := "movies", "movie-set"
	if typ == typeShow {
		family, setFamily = "shows", "show-set"
	}
	sets, err := c.titleSets(ctx, family, setFamily, tmdbID)
	if err != nil {
		return bundle{}, err
	}
	b := bundle{}
	for _, s := range sets {
		entity := s.Movie
		if typ == typeShow {
			entity = s.Show
		}
		if entity == nil || string(entity.ID) != tmdbID {
			continue
		}
		if out := setOf(s, entity, ""); len(out.Art) > 0 {
			b.Sets = append(b.Sets, out)
		}
	}
	if typ == typeMovie {
		collections, err := c.movieCollectionSets(ctx, tmdbID)
		if err != nil {
			return bundle{}, err
		}
		b.Sets = append(b.Sets, collections...)
	}
	return b, nil
}

// titleSets reads every set made for a title, a few at a time, in Mediux's
// order. A title Mediux doesn't have has none.
func (c *mediuxClient) titleSets(ctx context.Context, family, setFamily, id string) ([]apiSet, error) {
	var summaries []apiSetSummary
	err := c.get(ctx, "/"+family+"/"+id+"/sets", "", &summaries, nil)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	bodies := make([]*apiSet, len(summaries))
	errs := make([]error, len(summaries))
	var wg sync.WaitGroup
	for i, sum := range summaries {
		if !numericID(string(sum.ID)) {
			continue
		}
		wg.Add(1)
		go func(i int, sum apiSetSummary) {
			defer wg.Done()
			var s apiSet
			err := c.get(ctx, "/"+setFamily+"/"+string(sum.ID), sum.UpdatedAt, &s, nil)
			switch {
			case errors.Is(err, errNotFound): // removed since the list was made
			case err != nil:
				errs[i] = err
			default:
				bodies[i] = &s
			}
		}(i, sum)
	}
	wg.Wait()
	var out []apiSet
	for i, s := range bodies {
		if errs[i] != nil {
			return nil, errs[i]
		}
		if s != nil {
			out = append(out, *s)
		}
	}
	return out, nil
}

// movieCollectionSets turns the collection sets that cover this movie into
// candidates like its own sets. Collection covers and other movies are left out.
func (c *mediuxClient) movieCollectionSets(ctx context.Context, movieID string) ([]set, error) {
	info, err := c.title(ctx, typeMovie, movieID)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Collection == nil || !numericID(string(info.Collection.ID)) {
		return nil, nil
	}
	sets, err := c.titleSets(ctx, "collections", "collection-set", string(info.Collection.ID))
	if err != nil {
		return nil, err
	}
	var out []set
	for _, s := range sets {
		if s.Collection == nil {
			continue
		}
		name := s.Collection.Title
		if name == "" {
			name = info.Collection.Title
		}
		if name == "" {
			name = "Collection"
		}
		for i := range s.Collection.Movies {
			m := &s.Collection.Movies[i]
			if string(m.ID) != movieID {
				continue
			}
			if cs := setOf(s, m, name); len(cs.Art) > 0 {
				out = append(out, cs)
			}
		}
	}
	return out, nil
}

// setOf turns one set's images for one title into a candidate set.
func setOf(s apiSet, e *apiEntity, collection string) set {
	id := string(s.ID)
	out := set{ID: id, Creator: s.Creator.Username, Title: strings.TrimSpace(s.Title), Popularity: float64(s.DownloadCount), Collection: collection}
	out.Updated, _ = time.Parse(time.RFC3339Nano, s.UpdatedAt)
	add := func(img *apiImage, kind string, season, episode int) {
		if img == nil || !assetID.MatchString(img.ID) {
			return
		}
		at, _ := time.Parse(time.RFC3339Nano, img.UpdatedAt)
		ext := strings.ToLower(strings.TrimPrefix(img.Extension, "."))
		if !imageExt.MatchString(ext) {
			ext = ""
		}
		out.Art = append(out.Art, artwork{ID: img.ID, Ext: ext, Creator: s.Creator.Username, Kind: kind, SetID: id,
			Season: season, Episode: episode, Popularity: out.Popularity, Modified: at, Language: mediuxLanguage(img.Language)})
	}
	add(e.Poster, kindPoster, 0, 0)
	add(e.Backdrop, kindBackdrop, 0, 0)
	add(e.Logo, kindLogo, 0, 0)
	for _, se := range e.Seasons {
		add(se.Poster, kindSeason, se.SeasonNumber, 0)
		for _, ep := range se.Episodes {
			add(ep.Titlecard, kindStill, se.SeasonNumber, ep.EpisodeNumber)
		}
	}
	return out
}

// ---- titles ------------------------------------------------------------------

// titleInfo is a show or movie's details on Mediux.
type titleInfo struct {
	Title        string `json:"title"`
	Year         int    `json:"year"`
	FirstAirDate string `json:"firstAirDate"`
	ReleaseDate  string `json:"releaseDate"`
	Seasons      []struct {
		SeasonNumber int `json:"seasonNumber"`
		Episodes     []struct {
			EpisodeNumber int `json:"episodeNumber"`
		} `json:"episodes"`
	} `json:"seasons"`
	Collection *struct {
		ID    flexID `json:"id"`
		Title string `json:"title"`
	} `json:"collection"`
}

type titleEntry struct {
	info  titleInfo
	err   error
	until time.Time
}

// title reads a show or movie's details, kept for a while. errNotFound means
// Mediux doesn't have it.
func (c *mediuxClient) title(ctx context.Context, typ mediaType, tmdbID string) (titleInfo, error) {
	if !numericID(tmdbID) {
		return titleInfo{}, errNotFound
	}
	path := "/movies/" + tmdbID
	if typ == typeShow {
		path = "/shows/" + tmdbID
	}
	c.titleMu.Lock()
	if e, ok := c.titles[path]; ok && time.Now().Before(e.until) {
		c.titleMu.Unlock()
		return e.info, e.err
	}
	c.titleMu.Unlock()
	var info titleInfo
	err := c.get(ctx, path, "", &info, nil)
	ttl := titleCacheTime
	switch {
	case errors.Is(err, errNotFound):
		ttl = time.Hour
	case err != nil:
		// A passing problem (a pause, an outage, our own deadline): ask again next time.
		return titleInfo{}, err
	}
	c.titleMu.Lock()
	if len(c.titles) > 5000 {
		c.titles = map[string]titleEntry{}
	}
	c.titles[path] = titleEntry{info, err, time.Now().Add(ttl)}
	c.titleMu.Unlock()
	return info, err
}

// showStructure lists a show's seasons and episodes as Mediux knows them
// (TMDB numbering). Callers fall back to the seasons and episodes that have
// artwork when this fails.
func (c *mediuxClient) showStructure(ctx context.Context, tmdbID string) (map[int][]int, error) {
	info, err := c.title(ctx, typeShow, tmdbID)
	seasons := map[int][]int{}
	if errors.Is(err, errNotFound) {
		return seasons, nil
	}
	if err != nil {
		return seasons, err
	}
	for _, s := range info.Seasons {
		seasons[s.SeasonNumber] = nil
		for _, e := range s.Episodes {
			seasons[s.SeasonNumber] = append(seasons[s.SeasonNumber], e.EpisodeNumber)
		}
	}
	return seasons, nil
}

// titleOf returns a movie or show's name and year as Mediux lists it.
func (c *mediuxClient) titleOf(ctx context.Context, typ mediaType, tmdbID string) (string, int) {
	info, err := c.title(ctx, typ, tmdbID)
	if err != nil {
		return "", 0
	}
	year := info.Year
	if year == 0 {
		year = yearOf(info.ReleaseDate + info.FirstAirDate)
	}
	return info.Title, year
}

// showByTVDB maps a TVDB show ID to the TMDB ID Mediux uses.
func (c *mediuxClient) showByTVDB(ctx context.Context, tvdbID string) (string, error) {
	if !numericID(tvdbID) {
		return "", nil
	}
	return c.lookup(ctx, "/shows/tvdb/"+tvdbID)
}

// movieByTVDB maps a TVDB movie ID to the TMDB ID Mediux uses.
func (c *mediuxClient) movieByTVDB(ctx context.Context, tvdbID string) (string, error) {
	if !numericID(tvdbID) {
		return "", nil
	}
	return c.lookup(ctx, "/movies/tvdb/"+tvdbID)
}

// ---- indexes -------------------------------------------------------------------

// chunkedIndex is one of Mediux's indexes (every show, every movie, every
// creator), split into chunks. Only chunks that changed are read again.
type chunkedIndex[T any] struct {
	path  string
	every time.Duration

	mu       sync.Mutex
	chunks   map[string]indexChunk[T]
	complete bool // every chunk has been read at least once
	gen      int  // counts the snapshots published, so derived lookups know when to rebuild
	readAt   time.Time
	err      error
	loading  chan struct{}
}

type indexChunk[T any] struct {
	stamp   string
	entries []T
}

var chunkPath = regexp.MustCompile(`^/(shows|movies|collections|users)/chunks/[A-Za-z0-9_-]{1,32}$`)

// ensure makes sure the index is loaded. A first load is waited for; a stale
// index is read again in the background while the old one keeps answering.
func (ix *chunkedIndex[T]) ensure(ctx context.Context, c *mediuxClient) error {
	ix.mu.Lock()
	if time.Since(ix.readAt) < ix.every {
		switch {
		case ix.chunks != nil:
			ix.mu.Unlock()
			return nil
		case ix.err != nil: // the last load failed: wait a few minutes before the next
			err := ix.err
			ix.mu.Unlock()
			return err
		}
	}
	loading := ix.loading
	if loading == nil {
		loading = make(chan struct{})
		ix.loading = loading
		go ix.load(c, loading)
	}
	have := ix.chunks != nil
	ix.mu.Unlock()
	if have {
		return nil
	}
	select {
	case <-loading:
	case <-ctx.Done():
		return ctx.Err()
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.chunks == nil {
		if ix.err != nil {
			return ix.err
		}
		return fmt.Errorf("Mediux %s index isn't loaded", ix.path)
	}
	return nil
}

func (ix *chunkedIndex[T]) load(c *mediuxClient, done chan struct{}) {
	ctx, cancel := context.WithTimeout(inBackground(context.Background()), 10*time.Minute)
	defer cancel()
	next, missing, err := ix.read(ctx, c)
	ix.mu.Lock()
	if next != nil && (err == nil || len(next) > 0) {
		ix.chunks, ix.complete = next, missing == 0
		ix.gen++
	}
	if err == nil {
		ix.err = nil
		ix.readAt = time.Now()
	} else {
		ix.err = err
		// Try again in a few minutes, keeping whatever was read.
		ix.readAt = time.Now().Add(5*time.Minute - ix.every)
		log.Printf("Mediux %s index: %v", ix.path, err)
	}
	ix.loading = nil
	close(done)
	ix.mu.Unlock()
}

// read reads the manifest and every chunk that changed. missing counts the
// chunks that couldn't be read and have no earlier copy; err is the first
// failure, so the next read comes soon.
func (ix *chunkedIndex[T]) read(ctx context.Context, c *mediuxClient) (next map[string]indexChunk[T], missing int, err error) {
	var manifest []struct {
		Path      string `json:"path"`
		UpdatedAt string `json:"updatedAt"`
		ItemCount int    `json:"itemCount"`
	}
	if err := c.get(ctx, ix.path, "", &manifest, nil); err != nil {
		return nil, 0, err
	}
	ix.mu.Lock()
	old := ix.chunks
	ix.mu.Unlock()
	next = map[string]indexChunk[T]{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var firstErr error
	for _, m := range manifest {
		if !chunkPath.MatchString(m.Path) || !strings.HasPrefix(m.Path, ix.path+"/") {
			continue
		}
		stamp := m.UpdatedAt + "|" + strconv.Itoa(m.ItemCount)
		if ch, ok := old[m.Path]; ok && ch.stamp == stamp {
			mu.Lock()
			next[m.Path] = ch
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func(path, stamp string) {
			defer wg.Done()
			var entries []T
			body, err := c.fetch(ctx, path, "", false)
			if err == nil {
				err = decodeEnvelope(path, body, &entries, nil)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				if ch, ok := old[path]; ok {
					next[path] = ch // keep the last good copy
				} else {
					missing++
				}
				return
			}
			next[path] = indexChunk[T]{stamp, entries}
		}(m.Path, stamp)
	}
	wg.Wait()
	return next, missing, firstErr
}

// state says which snapshot is current and whether every chunk is in it.
func (ix *chunkedIndex[T]) state() (gen int, complete bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.gen, ix.complete
}

// all lists every entry in the index.
func (ix *chunkedIndex[T]) all() []T {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	var out []T
	for _, ch := range ix.chunks {
		out = append(out, ch.entries...)
	}
	return out
}

// indexEntry is one show or movie in Mediux's title index.
type indexEntry struct {
	ID               flexID `json:"id"`
	Title            string `json:"title"`
	Year             int    `json:"year"`
	HasSets          bool   `json:"hasSets"`
	ArtworkUpdatedAt string `json:"artworkUpdatedAt"`
}

func (c *mediuxClient) indexFor(typ mediaType) *chunkedIndex[indexEntry] {
	if typ == typeShow {
		return c.shows
	}
	return c.movies
}

type titleMatch struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Date  string `json:"date"`
}

// searchMovies finds Mediux movies by title. Used only when the file name has no ID.
func (c *mediuxClient) searchMovies(ctx context.Context, title string) ([]titleMatch, error) {
	return c.searchTitles(ctx, typeMovie, title)
}

// searchShows finds Mediux shows by title. Used only when other lookups fail.
func (c *mediuxClient) searchShows(ctx context.Context, title string) ([]titleMatch, error) {
	return c.searchTitles(ctx, typeShow, title)
}

// searchTitles looks a title up in Mediux's title index four ways, best first:
// exact (ignoring case), exact with or without a leading "The", starting with
// the text, then containing it. A "contains" search alone misses titles like
// "1917", whose first hits are other films with 1917 in the name, and "The
// Evil Dead" for "Evil Dead".
func (c *mediuxClient) searchTitles(ctx context.Context, typ mediaType, title string) ([]titleMatch, error) {
	ix := c.indexFor(typ)
	if err := ix.ensure(ctx, c); err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(title))
	if q == "" {
		return nil, nil
	}
	alt := "the " + q
	if strings.HasPrefix(q, "the ") {
		alt = strings.TrimSpace(q[4:])
	}
	entries := ix.all()
	sort.Slice(entries, func(i, j int) bool { return idLess(string(entries[i].ID), string(entries[j].ID)) })
	groups := [4][]titleMatch{}
	limits := [4]int{50, 50, 25, 25}
	for _, e := range entries {
		t := strings.ToLower(e.Title)
		g := -1
		switch {
		case t == q:
			g = 0
		case t == alt:
			g = 1
		case strings.HasPrefix(t, q):
			g = 2
		case strings.Contains(t, q):
			g = 3
		}
		if g < 0 || len(groups[g]) >= limits[g] || !numericID(string(e.ID)) {
			continue
		}
		date := ""
		if e.Year > 0 {
			date = strconv.Itoa(e.Year)
		}
		groups[g] = append(groups[g], titleMatch{string(e.ID), e.Title, date})
	}
	var res []titleMatch
	for _, g := range groups {
		res = append(res, g...)
	}
	return res, nil
}

// idLess orders numeric IDs by value.
func idLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// artworkCounts says which titles have sets on Mediux: 1 when they do, 0 when
// they don't (or Mediux doesn't know them), from the title index.
func (c *mediuxClient) artworkCounts(ctx context.Context, typ mediaType, ids []string) (map[string]int, error) {
	has, err := c.withSets(ctx, typ)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(ids))
	for _, id := range ids {
		counts[id] = 0
		if has[id] {
			counts[id] = 1
		}
	}
	return counts, nil
}

// withSets lists the titles that have sets, built once per index snapshot.
// A title missing from a half-read index would wrongly count as having none,
// so that's an error until the rest has been read.
func (c *mediuxClient) withSets(ctx context.Context, typ mediaType) (map[string]bool, error) {
	ix := c.indexFor(typ)
	if err := ix.ensure(ctx, c); err != nil {
		return nil, err
	}
	gen, complete := ix.state()
	if !complete {
		return nil, fmt.Errorf("Mediux's %s list isn't fully read yet; trying again shortly", strings.TrimPrefix(ix.path, "/"))
	}
	c.availMu.Lock()
	defer c.availMu.Unlock()
	if m, ok := c.avail[typ]; ok && c.availGen[typ] == gen {
		return m, nil
	}
	has := map[string]bool{}
	for _, e := range ix.all() {
		if e.HasSets {
			has[string(e.ID)] = true
		}
	}
	c.avail[typ], c.availGen[typ] = has, gen
	return has, nil
}

// creatorEntry is one creator in Mediux's creators directory.
type creatorEntry struct {
	Username      string `json:"username"`
	ContentCounts struct {
		Sets int `json:"sets"`
	} `json:"contentCounts"`
}

// creators searches Mediux usernames for the settings page: names starting
// with the text first, then the creators with the most sets.
func (c *mediuxClient) creators(ctx context.Context, q string) ([]string, error) {
	if err := c.creatorDir.ensure(ctx, c); err != nil {
		return nil, err
	}
	q = strings.ToLower(strings.TrimSpace(q))
	var found []creatorEntry
	for _, e := range c.creatorDir.all() {
		name := strings.TrimSpace(e.Username)
		if name == "" || len(name) > 128 || strings.ContainsAny(name, ",\r\n") {
			continue
		}
		if strings.Contains(strings.ToLower(name), q) {
			e.Username = name
			found = append(found, e)
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		a, b := strings.ToLower(found[i].Username), strings.ToLower(found[j].Username)
		if pa, pb := strings.HasPrefix(a, q), strings.HasPrefix(b, q); pa != pb {
			return pa
		}
		if found[i].ContentCounts.Sets != found[j].ContentCounts.Sets {
			return found[i].ContentCounts.Sets > found[j].ContentCounts.Sets
		}
		return a < b
	})
	seen := map[string]bool{}
	names := []string{}
	for _, e := range found {
		k := strings.ToLower(e.Username)
		if seen[k] {
			continue
		}
		seen[k] = true
		names = append(names, e.Username)
		if len(names) == 50 {
			break
		}
	}
	return names, nil
}

// ---- images ----------------------------------------------------------------------

// useOriginal says whether an image goes out as the creator's original file
// rather than Mediux's JPEG. Logos always keep their transparency.
func useOriginal(a artwork, quality string) bool {
	return a.Ext != "" && (quality == "original" || a.Kind == kindLogo)
}

// imageURL is the Mediux address Plex (or Discord) downloads an image from.
// Mediux's image host refuses query strings, so this carries no version: an
// image a creator replaces under the same ID keeps its address. Passing images
// through this container (relayPath) adds the version, so Plex notices.
func imageURL(a artwork, quality string) string {
	if useOriginal(a, quality) {
		return imageHost + "/assets/original/" + a.ID + "." + a.Ext
	}
	return imageHost + "/assets/jpg/" + a.ID + ".jpg"
}

// versionOf stamps an image with when it last changed.
func versionOf(a artwork) string {
	if a.Modified.IsZero() {
		return "0"
	}
	// Whole seconds as before; a fraction only when Mediux gives one.
	return a.Modified.UTC().Format("20060102150405.999999999")
}

// relayPath is this container's address for an image. The version changes
// whenever the artwork changes, so Plex downloads the new image.
func relayPath(a artwork, quality string) string {
	values := url.Values{}
	if useOriginal(a, quality) {
		values.Set("ext", a.Ext)
	} else {
		values.Set("key", "jpg")
	}
	values.Set("v", versionOf(a))
	return "/img/" + a.ID + "?" + values.Encode()
}

// thumbURL is a small preview of an image for the settings page.
func thumbURL(a artwork) string {
	size := "w300"
	if a.Kind == kindBackdrop {
		size = "w1920"
	}
	return imageHost + "/assets/" + size + "/" + a.ID + ".avif"
}

// assetExt looks up an image's file extension, for relayed images whose
// address doesn't carry it.
func (c *mediuxClient) assetExt(ctx context.Context, id string) (string, error) {
	if !assetID.MatchString(id) {
		return "", errNotFound
	}
	c.extMu.Lock()
	ext, ok := c.exts[id]
	c.extMu.Unlock()
	if ok {
		return ext, nil
	}
	var asset struct {
		Extension string `json:"extension"`
	}
	if err := c.get(ctx, "/assets/"+id, "", &asset, nil); err != nil {
		return "", err
	}
	ext = strings.ToLower(strings.TrimPrefix(asset.Extension, "."))
	if !imageExt.MatchString(ext) {
		return "", errors.New("Mediux didn't say the image's file type")
	}
	c.extMu.Lock()
	if len(c.exts) > 20000 {
		c.exts = map[string]string{}
	}
	c.exts[id] = ext
	c.extMu.Unlock()
	return ext, nil
}

// ---- languages -----------------------------------------------------------------

var languageNames = map[string]string{"english": "en", "spanish": "es", "french": "fr", "german": "de",
	"italian": "it", "portuguese": "pt", "brazilian portuguese": "pt-br", "japanese": "ja", "korean": "ko",
	"chinese": "zh", "simplified chinese": "zh-cn", "traditional chinese": "zh-tw", "russian": "ru",
	"arabic": "ar", "hindi": "hi", "dutch": "nl", "polish": "pl", "turkish": "tr", "swedish": "sv",
	"norwegian": "no", "danish": "da", "finnish": "fi"}

func normalizeLanguage(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if len(n) == 2 || (len(n) == 5 && n[2] == '-') {
		return n
	}
	return languageNames[n]
}

// mediuxLanguage reads an image's language code. "xx" is Mediux's code for
// artwork without text, which the selection rules call "".
func mediuxLanguage(code string) string {
	l := normalizeLanguage(code)
	if l == "xx" {
		return ""
	}
	return l
}

// plexLanguage turns Plex's "en-US" into the codes Mediux artwork uses.
func plexLanguage(header string) string {
	l := strings.ToLower(strings.TrimSpace(header))
	switch l {
	case "pt-br", "zh-cn", "zh-tw":
		return l
	}
	if i := strings.IndexByte(l, '-'); i > 0 {
		l = l[:i]
	}
	if len(l) == 2 {
		return l
	}
	return ""
}

// ---- collections ------------------------------------------------------------------

// collectionMovie is one movie a collection set has artwork for.
type collectionMovie struct {
	TMDB          string `json:"tmdb"`
	Title         string `json:"title"`
	Year          int    `json:"year,omitempty"`
	Poster        bool   `json:"poster"`
	Background    bool   `json:"background"`
	PosterURL     string `json:"poster_url,omitempty"`
	BackgroundURL string `json:"background_url,omitempty"`
}

type collectionEntry struct {
	movies []collectionMovie
	until  time.Time
}

// collectionMovies lists the movies a collection set has posters or
// backgrounds for.
func (c *mediuxClient) collectionMovies(ctx context.Context, setID string) ([]collectionMovie, error) {
	if !numericID(setID) {
		return nil, errors.New("that isn't a Mediux set ID")
	}
	c.collectionMu.Lock()
	if e, ok := c.collectionCache[setID]; ok && time.Now().Before(e.until) {
		c.collectionMu.Unlock()
		return e.movies, nil
	}
	c.collectionMu.Unlock()
	var s apiSet
	err := c.get(ctx, "/collection-set/"+setID, "", &s, nil)
	if err != nil && !errors.Is(err, errNotFound) {
		return nil, err
	}
	movies := []collectionMovie{}
	if s.Collection != nil {
		for _, m := range s.Collection.Movies {
			if !numericID(string(m.ID)) {
				continue
			}
			cm := collectionMovie{TMDB: string(m.ID), Title: m.Title, Year: m.Year}
			art := setOf(apiSet{ID: s.ID}, &m, "")
			for _, a := range art.Art {
				switch a.Kind {
				case kindPoster:
					cm.Poster, cm.PosterURL = true, thumbURL(a)
				case kindBackdrop:
					cm.Background, cm.BackgroundURL = true, thumbURL(a)
				}
			}
			if cm.Poster || cm.Background {
				movies = append(movies, cm)
			}
		}
	}
	sort.SliceStable(movies, func(i, j int) bool {
		if movies[i].Year != movies[j].Year {
			return movies[i].Year < movies[j].Year
		}
		return movies[i].Title < movies[j].Title
	})
	c.collectionMu.Lock()
	if len(c.collectionCache) > 2000 {
		c.collectionCache = map[string]collectionEntry{}
	}
	c.collectionCache[setID] = collectionEntry{movies, time.Now().Add(6 * time.Hour)}
	c.collectionMu.Unlock()
	return movies, nil
}
