package seerr

import (
	"math"
	"strconv"
	"strings"
)

// DownloadProgress sums the bytes for this request's tier. A season pack
// can appear once per episode; only count each download once. If any size
// is unknown there is no reliable denominator for a percentage.
func (r *MediaRequest) DownloadProgress() (done, total int64) {
	seen := make(map[string]bool)
	for i, item := range r.Downloads() {
		key := downloadKey(item, i)
		if seen[key] {
			continue
		}
		seen[key] = true
		size := roundBytes(item.Size)
		if size <= 0 {
			return 0, 0
		}
		total += size
		done += size - min(max(roundBytes(item.SizeLeft), 0), size)
	}
	return done, total
}

// downloadKey identifies the download an item belongs to: its downloadId, else
// the release's title and size, else its place in the list. A release Sonarr
// holds back (a delay profile, an unavailable download client) has no
// downloadId yet, and Sonarr lists it once per episode, each item with the
// same title and size.
func downloadKey(item DownloadItem, index int) string {
	if id := strings.TrimSpace(item.DownloadID); id != "" {
		return "download:" + id
	}
	if title := strings.TrimSpace(item.Title); title != "" {
		return "pending:" + title + "|" + strconv.FormatInt(roundBytes(item.Size), 10)
	}
	return "index:" + strconv.Itoa(index)
}

func roundBytes(n float64) int64 {
	return int64(math.Round(n))
}
