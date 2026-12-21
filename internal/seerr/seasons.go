package seerr

import (
	"errors"
	"slices"
)

// RequestSeasons translates Silo's selection to the Seerr request body.
// Only an empty selection requests all regular seasons. Zero means Specials.
func RequestSeasons(numbers []int32) (any, error) {
	if len(numbers) == 0 {
		return "all", nil
	}
	selected := slices.Clone(numbers)
	slices.Sort(selected)
	if selected[0] < 0 {
		return nil, errors.New("season numbers must be nonnegative")
	}
	return slices.Compact(selected), nil
}

// MatchesSeasons checks the actual order. Seerr can silently drop seasons
// already requested or available, or Specials when disabled in its settings.
func (r *MediaRequest) MatchesSeasons(order CreateRequestBody) bool {
	if order.MediaType != "tv" || order.Seasons == "all" {
		return true
	}
	want, ok := order.Seasons.([]int32)
	if !ok || len(want) == 0 || len(want) != len(r.Seasons) {
		return false
	}
	missing := make(map[int32]bool, len(want))
	for _, n := range want {
		if n < 0 {
			return false
		}
		missing[n] = true
	}
	for _, row := range r.Seasons {
		if row.SeasonNumber == nil || !missing[*row.SeasonNumber] {
			return false
		}
		delete(missing, *row.SeasonNumber)
	}
	return len(missing) == 0
}

// Older plugins always sent "all" for series. For a known legacy ID,
// Seerr may include an announced season beyond the host's aired list.
// Keep the selected seasons for the scope, status and progress checks.
// Never use this to find an order or to confirm a new submission.
func (r *MediaRequest) LimitLegacySeasons(order CreateRequestBody) {
	want, scoped := order.Seasons.([]int32)
	if !scoped || len(r.Seasons) <= len(want) || slices.Contains(want, 0) {
		return
	}
	filtered := r.Seasons[:0]
	for _, row := range r.Seasons {
		if row.SeasonNumber == nil || *row.SeasonNumber <= 0 || slices.Contains(want, *row.SeasonNumber) {
			filtered = append(filtered, row)
		}
	}
	r.Seasons = filtered
}

// Season details come from the TV detail endpoint. A request list alone
// cannot prove that one request covers the entire series.
type seasonDetail struct {
	SeasonNumber *int32 `json:"seasonNumber"`
	EpisodeCount *int   `json:"episodeCount"`
}

// Match Seerr's "all" rule, excluding specials and empty seasons.
func regularSeasons(details []seasonDetail) []int32 {
	var regular []int32
	for _, season := range details {
		if season.SeasonNumber == nil || *season.SeasonNumber < 0 || season.EpisodeCount == nil || *season.EpisodeCount < 0 {
			return nil
		}
		if *season.SeasonNumber != 0 && *season.EpisodeCount > 0 {
			regular = append(regular, *season.SeasonNumber)
		}
	}
	return regular
}

// DownloadsFor restricts the tier's series-wide queue to the selected seasons.
// An item with no episode metadata cannot establish progress on that scope.
func (r *MediaRequest) DownloadsFor(order CreateRequestBody) []DownloadItem {
	items := r.Downloads()
	numbers, scoped := order.Seasons.([]int32)
	if !scoped {
		return items
	}
	var selected []DownloadItem
	for _, item := range items {
		if item.Episode != nil && item.Episode.SeasonNumber != nil && slices.Contains(numbers, *item.Episode.SeasonNumber) {
			selected = append(selected, item)
		}
	}
	return selected
}

// StatusFor keeps series-wide availability from completing a scoped request
// while its Specials are pending, or hiding a finished subset of a series.
func (r *MediaRequest) StatusFor(order CreateRequestBody) string {
	status := MapStatus(r.Status, r.MediaStatus())
	if _, scoped := order.Seasons.([]int32); !scoped || status == "failed" {
		return status
	}
	complete := len(r.Seasons) > 0
	for _, row := range r.Seasons {
		switch row.Status {
		case StatusRequestFailed, StatusRequestDeclined:
			return "failed"
		case StatusRequestCompleted:
		default:
			complete = false
		}
	}
	if complete || r.Status == StatusRequestCompleted {
		return "completed"
	}
	return "queued"
}
