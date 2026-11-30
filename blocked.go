package main

import (
	"path/filepath"
	"slices"

	"github.com/beilunyang/openhongguo/sdk/model"
)

// blockedSeries keeps the title so settings can name a series even when offline.
type blockedSeries struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type blocklist struct {
	store *store[blockedSeries]
	list  []blockedSeries
	ids   map[string]bool
	rev   int
}

func loadBlocked(dir string) *blocklist {
	b := &blocklist{ids: map[string]bool{}}
	b.store, b.list = openStore[blockedSeries](filepath.Join(dir, "blocked.json"))
	for _, k := range b.list {
		b.ids[k.ID] = true
	}
	return b
}

func (b *blocklist) add(k card) {
	if k.ID == "" || b.ids[k.ID] {
		return
	}
	b.list = append(b.list, blockedSeries{ID: k.ID, Title: k.Title})
	b.ids[k.ID] = true
	b.rev++
	b.store.put(b.list)
}

func (b *blocklist) remove(id string) {
	if !b.ids[id] {
		return
	}
	b.list = slices.DeleteFunc(b.list, func(k blockedSeries) bool { return k.ID == id })
	delete(b.ids, id)
	b.rev++
	b.store.put(b.list)
}

// visibleCards keeps the grid from scanning the whole feed on each scroll frame.
// The raw cards stay in the feed for pagination and for restoring a series.
func (f *feed) visibleCards(b *blocklist) []card {
	if len(b.ids) == 0 {
		return f.cards
	}
	if f.filtered == nil || f.blockRev != b.rev {
		f.filtered = slices.DeleteFunc(slices.Clone(f.cards), func(k card) bool { return b.ids[k.ID] })
		f.blockRev = b.rev
	}
	return f.filtered
}

func (b *blocklist) visibleHotItems(items []model.HotItem) []model.HotItem {
	if len(b.ids) == 0 {
		return items
	}
	return slices.DeleteFunc(slices.Clone(items), func(it model.HotItem) bool { return b.ids[it.SeriesID] })
}
