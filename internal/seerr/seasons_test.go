package seerr

import "testing"

func TestMediaStatusForSeasons(t *testing.T) {
	r := MediaRequest{Media: MediaInfo{
		Status: MediaStatusPartiallyAvailable, Status4K: MediaStatusUnknown,
		Seasons: []SeasonStatus{
			{SeasonNumber: 1, Status: MediaStatusAvailable, Status4K: MediaStatusProcessing},
			{SeasonNumber: 2, Status: MediaStatusProcessing},
			{SeasonNumber: 3, Status: MediaStatusPending},
			{SeasonNumber: 4, Status: MediaStatusUnknown},
		},
	}}
	cases := []struct {
		name    string
		is4k    bool
		seasons []int
		want    int
	}{
		{"no seasons: whole media", false, nil, MediaStatusPartiallyAvailable},
		{"available", false, []int{1}, MediaStatusAvailable},
		{"available and processing", false, []int{1, 2}, MediaStatusPartiallyAvailable},
		{"processing and pending", false, []int{2, 3}, MediaStatusProcessing},
		{"pending", false, []int{3}, MediaStatusPending},
		{"unknown", false, []int{4}, MediaStatusUnknown},
		{"not listed by Seerr", false, []int{9}, MediaStatusUnknown},
		{"4k tier", true, []int{1}, MediaStatusProcessing},
		{"4k no seasons", true, nil, MediaStatusUnknown},
	}
	for _, c := range cases {
		r.Is4K = c.is4k
		if got := r.MediaStatusForSeasons(c.seasons); got != c.want {
			t.Errorf("%s: want %d, got %d", c.name, c.want, got)
		}
	}

	// Without per-season statuses the media status stands.
	bare := MediaRequest{Media: MediaInfo{Status: MediaStatusProcessing}}
	if got := bare.MediaStatusForSeasons([]int{3}); got != MediaStatusProcessing {
		t.Errorf("no season list: want %d, got %d", MediaStatusProcessing, got)
	}
}

func TestCoversAnySeason(t *testing.T) {
	r := MediaRequest{Seasons: []RequestSeason{{SeasonNumber: 2}, {SeasonNumber: 3}}}
	if !r.CoversAnySeason([]int{3, 4}) || r.CoversAnySeason([]int{1}) || !r.CoversAnySeason(nil) {
		t.Fatal("CoversAnySeason: wrong overlap")
	}
	if !(&MediaRequest{}).CoversAnySeason([]int{1}) {
		t.Fatal("a request without a season list must still match")
	}
}

func TestSelectExistingRequestHonoursSeasons(t *testing.T) {
	reqs := []MediaRequest{
		{ID: 8, Status: StatusRequestApproved, Media: MediaInfo{TMDBID: 42, MediaType: "tv"}, Seasons: []RequestSeason{{SeasonNumber: 3}}},
		{ID: 9, Status: StatusRequestApproved, Media: MediaInfo{TMDBID: 42, MediaType: "tv"}, Seasons: []RequestSeason{{SeasonNumber: 1}}},
	}
	if got := selectExistingRequest(reqs, "tv", 42, false, nil, []int{3}); got == nil || got.ID != 8 {
		t.Fatalf("season 3: want request 8, got %+v", got)
	}
	if got := selectExistingRequest(reqs, "tv", 42, false, nil, nil); got == nil || got.ID != 9 {
		t.Fatalf("whole series: want newest request 9, got %+v", got)
	}
	if got := selectExistingRequest(reqs, "tv", 42, false, nil, []int{5}); got != nil {
		t.Fatalf("season 5: want no match, got %+v", got)
	}
}

// Seerr drops specials from a request when it has them disabled; the request
// still completes once the seasons Seerr accepted are available.
func TestMediaStatusForSeasonsIgnoresSeasonsSeerrDropped(t *testing.T) {
	r := MediaRequest{
		Seasons: []RequestSeason{{SeasonNumber: 2}},
		Media: MediaInfo{Status: MediaStatusPartiallyAvailable, Seasons: []SeasonStatus{
			{SeasonNumber: 1, Status: MediaStatusUnknown},
			{SeasonNumber: 2, Status: MediaStatusAvailable},
		}},
	}
	if got := r.MediaStatusForSeasons([]int{0, 2}); got != MediaStatusAvailable {
		t.Fatalf("want %d, got %d", MediaStatusAvailable, got)
	}
}
