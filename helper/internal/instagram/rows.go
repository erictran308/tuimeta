// SPDX-License-Identifier: AGPL-3.0-or-later

package instagram

// Rows of the timeline without a post of their own (media) can still hold
// posts: Instagram's "Suggested for you" (explore_story) rows, and units of
// several suggested reels. Their shape isn't known for sure, so a row is
// searched for media dicts a few levels down, rather than read as one
// shape that would drop them all the day it changes.

import (
	"bytes"
	"encoding/json"
	"slices"
)

const (
	// rowDepth is how deep in a row's value a post is looked for: the
	// value is 0, what an object or a list holds one more.
	rowDepth = 3
	// rowPosts is the most posts one row gives.
	rowPosts = 20
)

// preferred are the keys a post is looked for under first, in this order;
// the first that holds one is the row's post, and other keys aren't
// searched.
var preferred = []string{"media_or_ad", "media", "clips_item", "clip", "item"}

// postless are rows known to hold no post (people to follow, a tray of
// stories, tags, the "you're all caught up" mark): not searched.
var postless = []string{"end_of_feed_demarcator", "stories_netego", "suggested_hashtags", "suggested_users"}

// adRows are the fields that make a row an ad, whatever else it holds:
// counted as ads and never searched, since an ad's items after the first
// carry no mark of an ad of their own and would pass for suggested posts.
var adRows = []string{"ad", "ad4ad_in_webfeed"}

// suggestionRows are the fields that make a row with a post of its own one
// Instagram picked: the post is marked suggested.
var suggestionRows = []string{"explore_story"}

// suggestionRow reports whether a row has a field that makes its posts
// suggested ones (suggestionRows).
func suggestionRow(item map[string]json.RawMessage) bool {
	return slices.ContainsFunc(suggestionRows, func(k string) bool {
		_, ok := item[k]
		return ok
	})
}

// adKey is the first of an item's fields (feedRow's, which leaves out
// stubs) that make it an ad, or "": a list of them, or an ad as Instagram
// sends one, with its ad_id or its items (a row's other information about
// ads, a tracking token say, isn't one).
func adKey(item map[string]json.RawMessage) string {
	for _, k := range adRows {
		v, ok := item[k]
		if !ok {
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(v, &obj) != nil || present(obj["ad_id"]) || present(obj["items"]) {
			return k
		}
	}
	return ""
}

// holds reports whether a row's field holds something: a list with
// anything in it, or an object with a field besides its type's name that
// isn't empty. A stub such as {"__typename":"XDTAd"} on a row of another
// kind is no row, neither an ad nor a suggestion.
func holds(v json.RawMessage) bool {
	v = bytes.TrimSpace(v)
	if !present(v) {
		return false
	}
	switch v[0] {
	case '[':
		var list []json.RawMessage
		if json.Unmarshal(v, &list) != nil {
			return false
		}
		return slices.ContainsFunc(list, func(x json.RawMessage) bool { return present(x) })
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(v, &obj) != nil {
			return false
		}
		for k, x := range obj {
			if k != "__typename" && present(x) {
				return true
			}
		}
	}
	return false
}

// rowMedia is the media dicts in a row's value, in order, at most
// rowPosts.
func rowMedia(v json.RawMessage) []json.RawMessage {
	var found []json.RawMessage
	searchRow(v, 0, &found)
	return found
}

func searchRow(v json.RawMessage, depth int, found *[]json.RawMessage) {
	if depth > rowDepth || len(*found) >= rowPosts {
		return
	}
	v = bytes.TrimSpace(v)
	if len(v) == 0 {
		return
	}
	switch v[0] {
	case '[':
		var list []json.RawMessage
		if json.Unmarshal(v, &list) != nil {
			return
		}
		for _, e := range list {
			searchRow(e, depth+1, found)
		}
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(v, &obj) != nil {
			return
		}
		if looksLikeMedia(obj) {
			// A carousel's parts are inside it: one post, not several.
			*found = append(*found, v)
			return
		}
		for _, k := range preferred {
			before := len(*found)
			if c, ok := obj[k]; ok {
				searchRow(c, depth+1, found)
			}
			if len(*found) > before {
				return
			}
		}
		for _, k := range sortedKeys(obj) {
			if !slices.Contains(preferred, k) {
				searchRow(obj[k], depth+1, found)
			}
		}
	}
}

// looksLikeMedia reports whether obj is a media dict: a media_type, a
// shortcode, and pictures or a video.
func looksLikeMedia(obj map[string]json.RawMessage) bool {
	if !present(obj["media_type"]) || !present(obj["code"]) {
		return false
	}
	for _, k := range []string{"image_versions2", "carousel_media", "video_versions", "video_dash_manifest"} {
		if present(obj[k]) {
			return true
		}
	}
	return false
}

func sortedKeys(obj map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// rowKey is what a row is called: its key, or of several, the first (in
// order) that holds an object or a list.
func rowKey(item map[string]json.RawMessage) string {
	keys := sortedKeys(item)
	for _, k := range keys {
		if v := bytes.TrimSpace(item[k]); len(v) > 0 && (v[0] == '{' || v[0] == '[') {
			return k
		}
	}
	if len(keys) > 0 {
		return keys[0]
	}
	return ""
}

// schemaName reports whether a row's key reads as one of Instagram's own
// field names (lower case, digits and _, at most 40), which the log may
// say; anything else is counted as "other".
func schemaName(k string) bool {
	if k == "" || len(k) > 40 || k[0] < 'a' || k[0] > 'z' {
		return false
	}
	for _, r := range k {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// rowCount is how many rows of a kind a page had, and how many held posts.
type rowCount struct {
	rows, withPosts int
}

// countRow counts one more row of kind key in rows, and returns its count.
func countRow(rows map[string]*rowCount, key string) *rowCount {
	count := rows[key]
	if count == nil {
		count = &rowCount{}
		rows[key] = count
	}
	count.rows++
	return count
}
