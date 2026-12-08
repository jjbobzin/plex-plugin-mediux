package main

// New sets for your titles: Mediux publishes a feed of the show, movie and
// collection sets made or changed each UTC day. The Dashboard reads the last
// week of it and keeps the sets for titles in your Plex libraries, the way
// AURA's home page does.

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"
)

// feedSet is one entry of Mediux's media-set feed.
type feedSet struct {
	Kind      string     `json:"kind"` // showSet, movieSet or collectionSet
	ID        flexID     `json:"id"`
	Title     string     `json:"title"`
	Creator   apiCreator `json:"creator"`
	CreatedAt string     `json:"createdAt"`
	UpdatedAt string     `json:"updatedAt"`
	Entity    struct {
		Kind  string `json:"kind"`
		ID    flexID `json:"id"`
		Title string `json:"title"`
		Year  int    `json:"year"`
	} `json:"entity"`
}

type feedMeta struct {
	Date      string `json:"date"`
	Truncated bool   `json:"truncated"`
	Previous  string `json:"previous"`
}

// feedDay matches the feed's own links to earlier days; anything else is
// never followed.
var feedDay = regexp.MustCompile(`^/feeds/media-sets/\d{4}-\d{2}-\d{2}$`)

// recentSets reads the feed for today and the days before it, newest first.
// truncated is true when Mediux cut a busy day short.
func (c *mediuxClient) recentSets(ctx context.Context, days int) (sets []feedSet, truncated bool, err error) {
	path := "/feeds/media-sets"
	for d := 0; d < days && path != ""; d++ {
		var page []feedSet
		var meta feedMeta
		if err := c.get(ctx, path, "", &page, &meta); err != nil {
			if len(sets) > 0 {
				return sets, truncated, nil // keep the days already read
			}
			return nil, false, err
		}
		sets = append(sets, page...)
		truncated = truncated || meta.Truncated
		path = ""
		if feedDay.MatchString(meta.Previous) {
			path = meta.Previous
		}
	}
	return sets, truncated, nil
}

// newSetItem is one new or changed set for a title you have.
type newSetItem struct {
	Type    mediaType `json:"type"`
	TMDB    string    `json:"tmdb"`
	Title   string    `json:"title"`
	Year    int       `json:"year,omitempty"`
	SetID   string    `json:"set_id"`
	Creator string    `json:"creator"`
	Changed time.Time `json:"changed"`
	New     bool      `json:"new"` // made in this window, not just changed
}

const newSetsDays = 7

// newSetsCache keeps the Dashboard's answer for a few minutes: the feed
// only changes as creators upload, and every page load would otherwise ask
// Mediux for a week of it.
type newSetsCache struct {
	mu    sync.Mutex
	at    time.Time
	items []newSetItem
	note  string
}

// newSets answers GET /api/new-sets.
func (ui *webUI) newSets(w http.ResponseWriter, r *http.Request) {
	cfg := ui.settings.get()
	if !hasPlexToken(cfg.PlexServers) {
		writeJSON(w, 200, map[string]any{"configured": false, "items": []any{}})
		return
	}
	c := &ui.newSetsCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < 10*time.Minute && r.URL.Query().Get("refresh") != "1" {
		writeJSON(w, 200, map[string]any{"configured": true, "items": c.items, "note": c.note, "days": newSetsDays})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	have := ui.plexHave(ctx)
	feed, truncated, err := ui.provider.mediux.recentSets(ctx, newSetsDays)
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	since := time.Now().AddDate(0, 0, -newSetsDays)
	seen := map[string]bool{}
	items := []newSetItem{}
	for _, f := range feed {
		var typ mediaType
		switch f.Kind {
		case "showSet":
			typ = typeShow
		case "movieSet":
			typ = typeMovie
		default:
			continue // collection sets reach their movies through Collections
		}
		tmdb := string(f.Entity.ID)
		if !numericID(tmdb) || !have[string(typ)+":"+tmdb] || seen[string(f.ID)] {
			continue
		}
		seen[string(f.ID)] = true
		changed, _ := time.Parse(time.RFC3339Nano, f.UpdatedAt)
		created, _ := time.Parse(time.RFC3339Nano, f.CreatedAt)
		items = append(items, newSetItem{Type: typ, TMDB: tmdb, Title: f.Entity.Title, Year: f.Entity.Year,
			SetID: string(f.ID), Creator: f.Creator.Username, Changed: changed, New: created.After(since)})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Changed.After(items[j].Changed) })
	note := ""
	if truncated {
		note = "Mediux shortened a busy day, so a few sets may be missing."
	}
	c.at, c.items, c.note = time.Now(), items, note
	writeJSON(w, 200, map[string]any{"configured": true, "items": items, "note": note, "days": newSetsDays})
}
